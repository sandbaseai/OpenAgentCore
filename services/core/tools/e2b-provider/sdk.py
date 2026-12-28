"""The version-pinned SDK boundary. No handwritten provider HTTP or envd RPC."""
import base64
import json
import shlex
from contextlib import nullcontext

import httpx
from e2b import Sandbox
from e2b.connection_config import ConnectionConfig
from e2b.exceptions import AuthenticationException, RateLimitException, SandboxException, ServiceBusyException
from e2b.retry import parse_retry_after
from e2b.sandbox.commands.command_handle import CommandExitException
from packaging.version import Version

import e2b.api.client_sync as api_client_sync
from e2b.api.client_sync import get_api_client
from e2b.api.client.api.sandboxes import get_sandboxes_metrics
from e2b.api.client.api.templates import get_v2_templates, get_templates_template_id
from e2b.api.client.models.template import Template
from e2b.api.client.models.sandboxes_with_metrics import SandboxesWithMetrics
from e2b.api.client.models.template_with_builds import TemplateWithBuilds
from e2b.api.client.types import UNSET

from state import Failure, record_upstream

from helper_contract_generated import SDK_VERSION, MAX_OUTPUT, MAX_COMMAND_INPUT

MAX_RETRY_AFTER = 3600  # Core's bound on an honored Retry-After, in seconds
# The refusal in the latest E2B API response; empty after an accepted one.
refusal = {}
# One helper process serves one request. Local receipt decisions never set this.
api_answered = False


def upstream_code(content):
    """Only expose known refusal codes. Short identifiers may contain secrets."""
    try:
        body = json.loads(content[:4096])
    except ValueError:
        return ''
    if not isinstance(body, dict):
        return ''
    error = body.get('error')
    nested = error if isinstance(error, dict) else {}
    for value in (body.get('error_code'), body.get('code'), error, nested.get('code'), nested.get('type')):
        if value in ('rate_limit_exceeded', 'concurrency_limit_exceeded',
                     'sandbox_capacity_unavailable', 'sandbox_no_compatible_node'):
            return value
    return ''


def capacity_refusal(content):
    """Only the SDK's explicit placement refusals prove no sandbox was created."""
    try:
        body = json.loads(content[:4096])
    except ValueError:
        return False
    return (isinstance(body, dict) and body.get('code') == 503 and isinstance(body.get('message'), str)
            and body.get('error_code') in ('sandbox_capacity_unavailable', 'sandbox_no_compatible_node'))


class RefusalObserver(httpx.BaseTransport):
    """Records the status, error code and Retry-After of an API refusal. The SDK
    still receives and maps every response; the SDK exceptions keep neither the
    error code nor Retry-After."""
    def __init__(self, transport):
        self.transport = transport

    def handle_request(self, request):
        global api_answered
        response = self.transport.handle_request(request)
        api_answered = response.status_code not in (429, 503)
        refusal.clear()
        if response.status_code >= 400:
            # Refusal bodies are small; reading caches them for the SDK.
            code = upstream_code(response.read()) if response.status_code in (429, 503) else ''
            retry_after = parse_retry_after(response.headers.get('Retry-After'))
            refusal.update(status=response.status_code, code=code,
                           capacity=response.status_code == 503 and capacity_refusal(response.content),
                           retry_after=min(retry_after, MAX_RETRY_AFTER) if retry_after is not None else 0)
        return response

    def close(self):
        # The wrapped transport belongs to the SDK's process-wide cache.
        pass


_sdk_transport = api_client_sync.get_transport


def observed_transport(*args, **kwargs):
    return RefusalObserver(_sdk_transport(*args, **kwargs))


# Every control-plane client of the pinned SDK takes its transport here.
api_client_sync.get_transport = observed_transport


def refused_status(error):
    """The HTTP status of the API refusal behind an SDK error, or None. An error
    without a status, such as the SDK failing to parse a refusal body, takes the
    status of the refusal that ended the latest response."""
    if isinstance(error, ServiceBusyException):
        return 503
    if isinstance(error, AuthenticationException):
        return 401
    status = getattr(error, 'status_code', None) if isinstance(error, SandboxException) else None
    if status is None:
        status = refusal.get('status')
    # The SDK reports some statuses as http.HTTPStatus members.
    return int(status) if isinstance(status, int) and not isinstance(status, bool) and 400 <= status <= 599 else None


def rate_limited(error):
    """An API refusal for rate limit (429) or capacity (503)."""
    return isinstance(error, RateLimitException) or refused_status(error) in (429, 503)


def upstream(error):
    """The API refusal behind an SDK error as a wire Upstream, or None."""
    return refused_upstream(refused_status(error))


def refused_upstream(status):
    """The wire Upstream of an API refusal with this status, or None."""
    if status is None:
        return None
    value = {'Status': status}
    if refusal.get('status') == status:
        if refusal['code']:
            value['Code'] = refusal['code']
        if refusal['retry_after']:
            value['RetryAfterSeconds'] = refusal['retry_after']
    return value


def check_rate_limit(response):
    """Raise rate_limited for a generated-SDK response refused with 429 or 503,
    which the generated client returns instead of raising."""
    if response.status_code in (429, 503):
        raise Failure('rate_limited', refused_upstream(int(response.status_code)))


def list_templates(config, remaining):
    cursor, seen, result = UNSET, set(), []
    for _ in range(20):
        client = get_api_client(ConnectionConfig(**sdk_options(config, remaining)))
        response = get_v2_templates.sync_detailed(client=client, next_token=cursor, limit=100)
        record_upstream(response)
        check_rate_limit(response)
        if response.status_code != 200 or not isinstance(response.parsed, list):
            raise Failure('invalid' if response.status_code in (400, 401, 403, 422) else 'unconfirmed')
        for item in response.parsed:
            if not isinstance(item, Template) or not isinstance(item.template_id, str):
                raise Failure('unconfirmed')
            names = [name for name in item.names if isinstance(name, str) and len(name) <= 128][:20]
            result.append({'id': item.template_id, 'names': names})
        if len(result) > 200:
            raise Failure('unconfirmed')
        cursor = response.headers.get('x-next-token')
        if not cursor:
            return result
        if len(cursor) > 4096 or cursor in seen:
            raise Failure('unconfirmed')
        seen.add(cursor)
    raise Failure('unconfirmed')


def list_builds(config, remaining):
    template = config['Template']
    cursor, seen, result = UNSET, set(), []
    for _ in range(20):
        client = get_api_client(ConnectionConfig(**sdk_options(config, remaining)))
        response = get_templates_template_id.sync_detailed(template_id=template, client=client,
                                                          next_token=cursor, limit=100)
        record_upstream(response)
        check_rate_limit(response)
        if response.status_code != 200 or not isinstance(response.parsed, TemplateWithBuilds):
            raise Failure('invalid' if response.status_code in (400, 401, 403, 404, 422) else 'unconfirmed')
        if response.parsed.template_id != template:
            raise Failure('unconfirmed')
        for build in response.parsed.builds:
            if build.status.value == 'ready' and type(build.cpu_count) is int and build.cpu_count > 0 and type(build.memory_mb) is int and build.memory_mb > 0:
                result.append({'id': str(build.build_id), 'cpus': build.cpu_count, 'memory_mib': build.memory_mb})
        if len(result) > 200:
            raise Failure('unconfirmed')
        cursor = response.headers.get('x-next-token')
        if not cursor:
            return result
        if len(cursor) > 4096 or cursor in seen:
            raise Failure('unconfirmed')
        seen.add(cursor)
    raise Failure('unconfirmed')


def sdk_options(config, remaining):
    # Explicit selectors survive the helper's removal of ambient E2B_* values.
    return {'api_key': config['APIKey'], 'api_url': config.get('APIURL') or 'https://api.e2b.app',
            'domain': config.get('Domain') or 'e2b.app', 'retries': 0, 'debug': False,
            'request_timeout': remaining()}


def validate_deployment(config, remaining):
    """Read the exact ready build through the pinned SDK, without allocating.

    Returns the build as read, for Core to record with the selection. Without
    Resources, Core adopts the ready build's CPU and memory as the selection."""
    resources = config.get('Resources')
    if resources is not None and (
            not isinstance(resources, dict) or type(resources.get('cpus')) is not int or
            not 1 <= resources['cpus'] <= 255 or
            type(resources.get('memory_mib')) is not int or
            not 512 <= resources['memory_mib'] <= 1048576 or
            resources.get('root_disk_mib', 0) != 0 or resources.get('environment_disk_mib', 0) != 0):
        raise Failure('invalid')
    template, build_id = config['Template'].split(':', 1)
    cursor, seen = UNSET, set()
    for _ in range(100):
        client = get_api_client(ConnectionConfig(**sdk_options(config, remaining)))
        response = get_templates_template_id.sync_detailed(template_id=template, client=client,
                                                          next_token=cursor, limit=100)
        record_upstream(response)
        check_rate_limit(response)
        if response.status_code != 200 or not isinstance(response.parsed, TemplateWithBuilds):
            raise Failure('unauthorized' if response.status_code in (401, 403) else 'invalid' if response.status_code in (400, 404, 422) else 'unconfirmed')
        result = response.parsed
        if result.template_id != template:
            raise Failure('invalid')
        matches = [build for build in result.builds if str(build.build_id) == build_id]
        if matches:
            build = matches[0]
            if (len(matches) != 1 or build.status.value != 'ready' or
                    type(build.cpu_count) is not int or build.cpu_count < 1 or
                    type(build.memory_mb) is not int or build.memory_mb < 1 or
                    resources is not None and (build.cpu_count != resources['cpus'] or
                                               build.memory_mb != resources['memory_mib'])):
                raise Failure('invalid')
            disk = build.disk_size_mb if type(build.disk_size_mb) is int and 0 < build.disk_size_mb < 2 ** 31 else None
            return {'Status': build.status.value, 'CPUs': build.cpu_count, 'MemoryMiB': build.memory_mb, 'RootDiskMiB': disk}
        cursor = response.headers.get('x-next-token')
        if not cursor:
            raise Failure('invalid')
        if len(cursor) > 4096 or cursor in seen:
            raise Failure('unconfirmed')
        seen.add(cursor)
    raise Failure('unconfirmed')


def read_metrics(config, sandbox_id, remaining):
    """Latest metrics point of one sandbox, or None when E2B reports none."""
    client = get_api_client(ConnectionConfig(**sdk_options(config, remaining)))
    response = get_sandboxes_metrics.sync_detailed(client=client, sandbox_ids=[sandbox_id])
    record_upstream(response)
    check_rate_limit(response)
    if (response.status_code != 200 or not isinstance(response.parsed, SandboxesWithMetrics) or
            not isinstance(response.parsed.sandboxes, dict)):
        raise Failure('unconfirmed')
    return response.parsed.sandboxes.get(sandbox_id)


def connection_material(sandbox):
    # The pinned SDK has no non-mutating attach method; connect can resume a VM.
    # Keep this deprecated constructor boundary isolated and covered by SDK tests.
    return {'sandbox_id': sandbox.sandbox_id, 'sandbox_domain': sandbox.sandbox_domain,
            'envd_version': str(sandbox._envd_version),
            'envd_access_token': sandbox._envd_access_token,
            'traffic_access_token': sandbox.traffic_access_token}


def restore(material, options):
    headers = {'E2b-Sandbox-Id': material['sandbox_id'],
               'E2b-Sandbox-Port': str(ConnectionConfig.envd_port)}
    if material['envd_access_token']:
        headers['X-Access-Token'] = material['envd_access_token']
    return Sandbox(**dict(material, envd_version=Version(material['envd_version']),
                         connection_config=ConnectionConfig(extra_sandbox_headers=headers, **options)))


def definitely_rejected(error):
    # These SDK classes/statuses represent an explicit refused Create. Transport
    # failures and arbitrary 5xx responses can conceal a committed allocation.
    status = refused_status(error)
    return (isinstance(error, (AuthenticationException, RateLimitException)) or
            isinstance(error, SandboxException) and error.status_code in (400, 401, 403, 404, 422) or
            status == 429 or status == 503 and refusal.get('capacity') is True)


def run(sandbox, command, remaining, user='runtime', observe_stage=None):
    raw = command.get('Stdin')
    data = base64.b64decode(raw, validate=True) if raw is not None else None
    if data is not None and len(data) > MAX_COMMAND_INPUT:
        raise Failure('invalid')
    args = command.get('Args')
    if not isinstance(args, list) or not args or any(not isinstance(arg, str) or '\0' in arg for arg in args):
        raise Failure('invalid')
    directory = command.get('Directory') or None
    if directory is not None and not directory.startswith('/'):
        raise Failure('invalid')
    counts = [0, 0]

    def bounded(index, text):
        counts[index] += len(text.encode())
        if counts[index] > MAX_OUTPUT:
            raise Failure('command_unconfirmed')

    try:
        with observe_stage('bootstrap_stream_open') if observe_stage else nullcontext():
            process = sandbox.commands.run(shlex.join(args), user=user, cwd=directory,
                                           background=True, stdin=data is not None,
                                           timeout=remaining(), request_timeout=remaining())
        if data is not None:
            # Avoid an oversized unary SDK message; every chunk is submitted once.
            for offset in range(0, len(data), 64 * 1024):
                sandbox.commands.send_stdin(process.pid, data[offset:offset + 64 * 1024],
                                            request_timeout=remaining())
            sandbox.commands.close_stdin(process.pid, request_timeout=remaining())
        try:
            with observe_stage('bootstrap_stream_completion') if observe_stage else nullcontext():
                result = process.wait(on_stdout=lambda text: bounded(0, text),
                                      on_stderr=lambda text: bounded(1, text))
        except CommandExitException as error:
            result = error
        return {'Stdout': result.stdout, 'Stderr': result.stderr, 'ExitCode': result.exit_code}
    except Failure:
        raise
    except Exception:
        raise Failure('command_unconfirmed') from None


def verify_team_template(config, remaining):
    """The pinned SDK's paginated team listing, not public template readability."""
    from e2b.api.client.api.templates import get_v2_templates
    from e2b.api.client.models.template import Template
    wanted = config['Template'].split(':', 1)[0]
    cursor, seen = UNSET, set()
    for _ in range(100):
        client = get_api_client(ConnectionConfig(**sdk_options(config, remaining)))
        response = get_v2_templates.sync_detailed(client=client, next_token=cursor, limit=100)
        record_upstream(response)
        check_rate_limit(response)
        if response.status_code in (401, 403):
            raise Failure('unauthorized')
        if response.status_code != 200 or not isinstance(response.parsed, list):
            raise Failure('unconfirmed')
        if len(response.parsed) > 100 or any(not isinstance(item, Template) for item in response.parsed):
            raise Failure('unconfirmed')
        if any(item.template_id == wanted for item in response.parsed):
            return
        cursor = response.headers.get('x-next-token')
        if not cursor:
            raise Failure('team_mismatch')
        if len(cursor) > 4096 or cursor in seen:
            raise Failure('unconfirmed')
        seen.add(cursor)
    raise Failure('unconfirmed')
