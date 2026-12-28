#!/usr/bin/env python3
"""Package an already qualified Docker Runtime as a pinned E2B template build."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile

from e2b import Template
from e2b.template_sync import build_api, main as sdk
from runtime_uploads import parallel_parts
from helper_contract_generated import SUSPEND_CONTROL_FILE

BASE = 'node:22.23.1-bookworm-slim@sha256:8607a9064d4a571140998ae9e52a3b3fcf9cff361d04642d5971e6cd76d39e27'
COMPUTE_PROFILES = {'2c2g': (2, 2048), '2c8g': (2, 8192), '4c8g': (4, 8192)}
parser = argparse.ArgumentParser()
parser.add_argument('--image', required=True, help='Qualified linux/amd64 Runtime image digest')
parser.add_argument('--name', required=True)
parser.add_argument('--api-key-file', type=Path, required=True)
parser.add_argument('--output', type=Path, required=True)
parser.add_argument('--compute-profile', choices=COMPUTE_PROFILES, default='2c2g')
args = parser.parse_args()
cpu_count, memory_mb = COMPUTE_PROFILES[args.compute_profile]
if not args.image.startswith('sha256:') or not args.output.is_absolute() or not args.api_key_file.is_absolute():
    parser.error('Use an image digest and absolute private key/output paths')
image = json.loads(subprocess.check_output(['docker', 'image', 'inspect', args.image]))[0]
if image['Architecture'] != 'amd64' or image['Os'] != 'linux':
    parser.error('A qualified Linux amd64 image is required')
environment = dict(value.split('=', 1) for value in image['Config']['Env']
                   if value.startswith(('HOME=', 'OAC_')))
dev_home = Path(os.environ.get('OAC_DEV_HOME') or Path.home() / '.oac')
if not dev_home.is_absolute():
    parser.error('OAC_DEV_HOME must be absolute')
state = dev_home / 'build/e2b'
state.mkdir(parents=True, exist_ok=True)
with tempfile.TemporaryDirectory(dir=state) as temporary:
    context = Path(temporary)
    tree = context / 'runtime'
    tree.mkdir()
    # These public ancestors are synthesized, not extracted from the Runtime.
    # Keep their archive modes independent of the caller's private umask.
    for parent in ['usr', 'usr/local', 'etc']:
        directory = tree / parent
        directory.mkdir()
        directory.chmod(0o755)
    container = subprocess.check_output(['docker', 'create', args.image], text=True).strip()
    try:
        for path in ['/usr/local/bin', '/usr/local/codex-resources', '/etc/codex', '/opt']:
            destination = tree / path.lstrip('/')
            with tempfile.TemporaryFile() as copied:
                result = subprocess.run(['docker', 'cp', container + ':' + path, '-'],
                                        stdout=copied, stderr=subprocess.PIPE)
                if result.returncode:
                    if path in ['/usr/local/codex-resources', '/etc/codex'] and b'Could not find the file' in result.stderr:
                        continue
                    raise RuntimeError('Cannot extract Runtime path: ' + path)
                copied.seek(0)
                with tarfile.open(fileobj=copied) as archive:
                    # Qualified images contain absolute native executable symlinks.
                    archive.extractall(destination.parent, filter='tar')
    finally:
        subprocess.run(['docker', 'rm', container], check=True, stdout=subprocess.DEVNULL)
    creative_tools = (tree / 'opt/oac-creative/install.sh').is_file()
    # The creative installer restores the same checksummed release in E2B.
    # Keep the MCP environment and wrapper, which are not part of that release.
    check_blender = creative_tools and (tree / 'opt/oac-creative/check_blender.py').is_file()
    restore_blender = check_blender and (tree / 'opt/oac-creative/install-blender.sh').is_file()

    def include_runtime(member):
        if restore_blender and member.name == 'opt/oac-creative/blender':
            return None
        return member

    bundle = context / 'runtime.tar.gz'
    with tarfile.open(bundle, 'w:gz') as archive:
        for entry in tree.iterdir():
            archive.add(entry, arcname=entry.name, filter=include_runtime)
    (context / 'runtime-env.json').write_text(json.dumps(environment))
    for name in ['init.py', 'managed_init.py', 'helper_contract_generated.py']:
        (context / name).write_bytes(Path(__file__).with_name(name).read_bytes())
    template = (Template(file_context_path=context).from_image(BASE)
                .run_cmd('apt-get update && apt-get install -y --no-install-recommends '
                         'ca-certificates bash git python3 python3-pip ripgrep util-linux '
                         '&& rm -rf /var/lib/apt/lists/*', user='root')
                .copy('runtime.tar.gz', '/root/runtime.tar.gz', user='root')
                .copy('runtime-env.json', '/etc/oac-runtime-env.json', user='root')
                .copy('init.py', '/opt/oac-e2b/init.py', user='root')
                .copy('managed_init.py', '/opt/oac-e2b/managed_init.py', user='root')
                .copy('helper_contract_generated.py', '/opt/oac-e2b/helper_contract_generated.py', user='root')
                .run_cmd('tar --no-same-owner -xzf /root/runtime.tar.gz -C / && rm /root/runtime.tar.gz '
                         '&& usermod -l runtime -d /home/runtime node '
                         '&& mkdir -p /home/runtime/.oac /environment/workspace /environment/staging /environment/initialization /environment/packages /workspace '
                         '&& chown -R 1000:1000 /home/runtime /environment '
                         '&& chmod 0700 /home/runtime/.oac /environment/staging '
                         '&& chmod 0444 /etc/oac-runtime-env.json '
                         '&& chmod 0555 /opt/oac-e2b /opt/oac-e2b/init.py /opt/oac-e2b/managed_init.py /opt/oac-e2b/helper_contract_generated.py', user='root')
                .set_user('runtime').set_workdir('/environment/workspace'))
    # /opt carries the pinned browser and npm payload, but not Debian packages.
    # Reinstall their system dependencies in E2B using the image's own installer.
    if creative_tools:
        template = template.run_cmd('sh /opt/oac-creative/install.sh --system-only', user='root')
    if check_blender:
        template = template.run_cmd('/opt/oac-creative/mcp/bin/python /opt/oac-creative/check_blender.py',
                                    user='runtime')
    with parallel_parts(sdk, build_api) as log:
        result = Template.build(template, name=args.name, cpu_count=cpu_count, memory_mb=memory_mb,
                                on_build_logs=log, api_key=args.api_key_file.read_text().strip())
    report = {'template': result.template_id + ':' + result.build_id, 'image': image['Id'],
              'runtime_sha256': hashlib.sha256(bundle.read_bytes()).hexdigest(), 'base': BASE,
              'creative_tools': creative_tools, 'compute_profile': args.compute_profile,
              'cpu_count': cpu_count, 'memory_mb': memory_mb}
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(json.dumps(report, indent=2) + '\n')
    print(json.dumps(report))
