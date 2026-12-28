# E2B Sandbox Provider helper

Core's E2B Sandbox Provider ([`sandbox/e2b`](../../internal/sandbox/e2b)) is a pure-Go adapter that runs this one-shot Python helper for each lifecycle and read operation. The helper uses the official E2B Python SDK 2.51.0 ([`requirements.lock`](requirements.lock)); it implements no provider HTTP, envd RPC, scheduler or network service. E2B uses direct placement: there is no node, and each sandbox's daemon connects to Core over the public URL. Runtime execution and Files use that daemon connection. [Sandbox Provider protocol](../../../../docs/sandbox-provider.md) owns the provider contract this adapter implements.

## Deployment

The deployment selects E2B with an account key and an immutable `templateID:build_UUID`; [Sandbox deployment](../../../../contracts/agents-api/sandbox-deployment.md) owns the selection, key replacement and reset rules. Build the template with [`build-template.py`](../../deploy/e2b/README.md#build-a-template); it carries the `managed_init.py` startup script that Create runs, and a template without it is rejected as `template_invalid`. The template is deployment configuration, not a public Environment Template.

The account key is stored encrypted in Core's database and is write-only. It reaches the helper only on standard input, never in a template, command argument, inherited environment, receipt or response. The helper, its dependency closure and licenses ship in the Core image; the [maintainer guide](../../../../docs/maintainers.md#runtime-images-and-helpers) builds it. The server needs no Python.

## Operations

| Helper operation | Core use | Behavior |
| --- | --- | --- |
| `create` | `Create` | Creates the sandbox once and runs `managed_init.py`; see [Create](#create) |
| `inspect` | `GetInfo` | Reads the sandbox by recorded ID, or by ownership metadata when no ID is recorded, and checks ownership, domain (an omitted domain is the configured one), template and resources |
| `renew` | `Renew` | Extends the lease of the running sandbox to the configured timeout, then rereads it |
| `kill` | `Kill` | Destroys every matching sandbox and confirms that none remains |
| `command` | `RunCommand` | Runs one bounded command as the Runtime user on a running sandbox whose bootstrap completed; output is limited to 1 MiB per stream |
| `compute`, `renew_compute` | `GetCompute`, `RenewCompute` | One sandbox spans every generation of an allocation, and the receipt records the current generation, the pause and the resume. A different confirmed generation is `not_found`. Without a receipt proving ownership, generation checks return `unconfirmed`, including during cleanup. `renew_compute` extends a running sandbox's lease and otherwise observes like `compute` |
| `suspend` | `Suspend` | Pauses the sandbox with the SDK's native memory snapshot, so the daemon survives and the paused sandbox is the snapshot. A pause that is dispatched but not seen complete is `unconfirmed`, never running |
| `resume` | `Resume` | Records the attempt as dispatched, then reconnects with `connect`; the same operation is never dispatched twice and a failure after dispatch is `unconfirmed`. A snapshot that does not match the paused sandbox, its endpoint or its template build is `checkpoint_unusable` before any native call, durably for the operation |
| `resume_compute` | `ResumeCompute` | Thaws the source only while it is running |
| `kill_compute`, `delete_snapshot` | `KillCompute`, `DeleteSnapshot` | Destroy the sandbox only for the generation that owns it; a superseded generation owns nothing |
| `command_compute` | `RunCommandCompute` | Runs one bounded command, such as the wake command, on the running current sandbox |
| `validate_deployment` | Deployment setup | Reads the template's builds and requires the exact build to be ready with the configured CPU and memory. Without configured resources the selection adopts the build's CPU and memory. Returns the build's status, CPU, memory and reported disk for Core to record; bounded to 30 seconds |
| `list_templates`, `list_builds` | [Configuration discovery](../../../../contracts/agents-api/sandbox-deployment.md#configuration-discovery) | Pages the key's visible templates (`GET /v2/templates`) or one template's ready builds, with a transient key. Results are capped at 200 and write no receipt |
| `observe` | Runtime observations | One allocation; see [Observations](#observations) |
| `verify_credential` | E2B key replacement | Up to 32 allocation references; see [Credential verification](#credential-verification) |

Compatible endpoints must return the SDK 2.51.0 template-list and template-build response models; the helper does not adapt other catalog shapes. E2B has no independently configurable disk limit, and sandbox inspection does not expose a build ID: build provenance comes from the validated create selector.

## Private JSON boundary

[`helper_contract.go`](../../internal/sandbox/e2b/helper_contract.go) owns the adapter-private wire types, version, operation and error vocabulary, and bounds. Its generator projects Python declarations into the helper and template sources, deriving managed-bootstrap fields from the Sandbox Provider types and the SDK version from the hashed dependency lock. The command-input limit comes from its shared Go contract. The generated modules have no SDK or repository dependency and ship with the frozen helper and protected template startup scripts.

Run `go generate ./services/core/internal/sandbox/e2b` from the repository root after changing these declarations. `make check-e2b-provider` and the Go adapter tests reject stale projections; both languages consume generated valid and invalid exchanges covering wire types, extra fields, operation/reference bounds and managed-bootstrap fields. The helper build copies those fixtures with its source before running the pinned-SDK suite.

The request and credentials arrive on standard input; standard output carries one bounded response with a sanitized error code. The helper removes ambient `E2B_*` and `PYTHON*` variables and calls the SDK only with the request's explicit API origin and sandbox domain. Each receipt is bound to those selectors, and a receipt without them belongs to the official endpoints (`https://api.e2b.app`, `e2b.app`). An endpoint change keeps earlier generations on their original API and sandbox domain; the candidate key must verify all retained ownership before an online switch.

## Receipts and state directory

The state directory is the fixed `/state/e2b` ([private Provider state](../../../../docs/configuration.md#compose-installations)), which Core creates when it loads the Provider. It must be owned by the helper's user and grant no group or other access, and it lives on durable private storage across Core restarts. Its receipts hold SDK connection material, ownership identities and one-shot creation claims; they are not Core execution state. Losing the directory cannot authorize recreation; after such a loss, Kill relies on the labelled listing alone to find every sandbox the allocation owns. Never delete receipts after an uncertain call.

A helper holds its allocation's lock until the SDK operation returns, even after Core's caller times out. Core tracks the helper's actual exit, and a credential change waits for running helpers without killing them. Helper exit never proves that a remote Create settled. Core serializes lifecycle requests per allocation and never replays Create.

## Create

1. Record `create_pending` with the bootstrap identity, then call `Sandbox.create` with the template, the configured timeout, the ownership metadata, `on_timeout=kill` and auto-resume disabled. A definite rejection records a settled `rejected` receipt with no sandbox IDs.
2. Record the sandbox ID and connection material, check the sandbox domain, then read the sandbox by ID and check its ownership metadata, template and resources before writing any credential. A mismatch records a settled rejection and returns `CreateSettled` with the error.
3. Check that `/opt/oac-e2b/managed_init.py` is readable, write the managed bootstrap input to `/root/.oac/e2b/managed-bootstrap.json` and run `managed_init.py` as root.

`managed_init.py` prepares the image as the [application-managed startup](../../deploy/e2b/README.md#startup-and-security-boundary) does, writes the [Runtime bootstrap](../../../../docs/runtime-bootstrap.md) file to `/home/runtime/runtime-bootstrap.json` (mode 0600, owned by UID 1000), sets the Environment and Session variables and starts `oac-daemon connect --profile default --bootstrap-file /home/runtime/runtime-bootstrap.json` as UID/GID 1000. It records process handoff in `/root/.oac/e2b/managed-ready.json` and refuses to run again once any launch record exists. `BootstrapComplete` becomes true when a later inspection reads that record with the expected identity; it does not prove enrollment or native readiness.

An unknown Create is never repeated. A Create whose connection material was lost can be discovered and destroyed but cannot resume bootstrap, and an unconfirmed startup requires reclaiming the whole allocation.

## Inspection and cleanup

Inspection accepts an omitted `SandboxInfo.sandbox_domain`, as allowed by the pinned SDK; an explicit domain must match the configured domain or its subdomains. Create connection objects and clients restored from saved connection material must always have a matching domain before envd access. Ownership, template and resource checks apply regardless of the observation domain. Inspection uses SDK metadata and ID reads only. SDK `connect` is used only in Resume, because it resumes paused compute. The version-pinned constructor that restores a client from saved connection material is confined to [`sdk.py`](sdk.py) and covered by a no-connect, no-create test. Resource drift fails inspection but still permits ownership-based cleanup.

`CreateSettled` proves that the original Create and bootstrap can no longer mutate; it is independent of `BootstrapComplete`. An empty lookup never settles an unknown Create; because Create records `create_pending` under the allocation lock before any SDK call, Kill alone treats an allocation with no receipt and an empty labelled listing as never created. A recorded sandbox that E2B reports as not found (HTTP 404) is absent. Kill destroys every matching sandbox, confirms that none remains and only then records a settled tombstone; it returns `State=absent` with `CreateSettled`. A settled rejected Create with no sandbox IDs proves absence without a cloud request, so GetInfo and Kill still succeed when the key is invalid. Ordinary missing compute has no such proof.

## Rate limits and capacity

An E2B API response with status 429 or 503 is the error code `rate_limited`. The helper observes control-plane responses through the pinned SDK's transport and returns the refusal as `Upstream`: the HTTP status, a recognized error code from a fixed list, and `Retry-After` in seconds, at most 3600. It never carries the message, URL or credential. Every other API refusal also reports its status, and Core logs the status and code of each refusal with the operation and allocation.

An HTTP 503 triggers cooldown even when a proxy or gateway cannot confirm whether creation completed. Only a structured capacity refusal proves absence for a 503. For other 503 responses, including an unknown creation outcome, Core observes the original allocation without issuing a second Create.

A confirmed refusal of Create records a settled `rejected` receipt and returns the creation-absence receipt, so Core receives `ErrCapacity` with the `Retry-After` and [retries under a fresh allocation](../../../../docs/sandbox-provider.md#operation-outcomes-and-retries). Any other refused operation keeps its unknown outcome.

One cooldown per E2B API origin holds back every Provider in the Core process after a refusal. It lasts 2, 5, 10, 20 and then 30 seconds with ±20% jitter, or a longer `Retry-After`. When it ends one probe runs alone, and only an observed control-plane HTTP response other than 429 or 503 (`APIAnswered=true`) reopens the origin. A local receipt decision leaves the probe available for the next request; a refusal of any call meanwhile, including one admitted earlier, extends the cooldown and outranks that answer. A Create during the cooldown returns `ErrCapacity` without a helper call, an observation is skipped, and other operations wait within their deadline. `kill`, `kill_compute` and `delete_snapshot` repeat a refused call up to four times; one still refused keeps the allocation's cleanup intent, and reconciliation retries it so a sandbox does not keep holding quota.

## Observations

`observe` reads the allocation's sandbox ID from its receipt without taking the allocation lock. It then runs one `GET /sandboxes/metrics` request for that sandbox and one listing of running sandboxes with the allocation's labels concurrently, within the caller's deadline; the listing stops once the sandbox has appeared. Only a sandbox that the listing confirms for exactly that allocation is reported, with the listing's start time. A malformed metrics point is unavailable. Observation never connects to, renews or changes a sandbox and writes no receipt. [Runtime observability](../../../../contracts/agents-api/runtime-observability.md) owns the field mapping.

## Credential verification

`verify_credential` checks the fixed build, the key's paginated team-owned template listing and each settled live receipt against the labelled sandbox listing. Template and sandbox scans each stop at 100 pages or the 30-second deadline. A missing or unsettled receipt, a repeated template cursor or an unconfirmed read never authorizes replacement, and no receipt changes. A readable public template does not prove that the key owns it. Core scans retained generations and allocation pages under one bounded verification context, then repeats the verification while provider calls are fenced, before it commits the new key. Authentication rejection, ownership mismatch and uncertainty return distinct fixed codes.

## Build and tests

The [maintainer guide](../../../../docs/maintainers.md#runtime-images-and-helpers) builds the helper. The artifact contains only regular files and directories with executable modes preserved, including the native `pyqwest` and `protobuf-py-ext` wheels. `--check` needs no account credential.

```sh
make check-e2b-provider
```

With `OAC_TEST_E2B_SDK_PYTHON` pointing at the pinned SDK environment, this runs this directory's tests and the [template scripts' tests](../../deploy/e2b/README.md#tests). The helper build runs this directory's suite and checks the relocated helper's `--check` report. These tests create no cloud resources.
