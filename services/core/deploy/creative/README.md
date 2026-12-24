# Creative Runtime tools

Use this image for browser-based visual Skills. It adds Python with venv support, curl, ZIP tools, FFmpeg/ffprobe, Noto Latin/CJK/emoji fonts and a lockfile-pinned Playwright Chromium to a qualified Debian Bookworm Runtime. Skill-specific npm/Python packages remain project dependencies; this image does not choose their versions or install every Skill.

For video authoring it also provides these commands in `/usr/local/bin`, backed by `/opt/oac-creative`:

| Command | Source |
| --- | --- |
| `remotion` | `@remotion/cli` and `remotion` at the version in `package.json`, with the Chrome Headless Shell that release downloads through `remotion browser ensure` |
| `hyperframes` | `hyperframes` at the version in `package.json`, using the Playwright Chromium |
| `apply_patch` | A link to the Runtime's `codex` binary, which runs Codex's own `*** Begin Patch` … `*** End Patch` implementation from an argument or stdin; present only when the image contains the Codex Harness |

`npx remotion` and `npx hyperframes` run these commands without a download. A versioned spec such as `npx hyperframes@0.8.30` or a project's own `npm install remotion` still uses the npm registry; the image does not pre-populate the npm cache. Remotion reads no browser variable and its download cache belongs to each project, so pass the preinstalled browser explicitly: `remotion render … --browser-executable="$REMOTION_BROWSER_EXECUTABLE"`, or `Config.setBrowserExecutable(process.env.REMOTION_BROWSER_EXECUTABLE)` in `remotion.config.ts`. The tool environment also disables HyperFrames telemetry, update checks, background self-updates and skills notices. Remotion has no telemetry and no update-check setting; only Remotion Studio checks the registry.

Build from the repository root with a qualified Linux amd64 Runtime image pinned by its registry manifest digest:

```sh
docker build --platform linux/amd64 \
  --build-arg RUNTIME_IMAGE=registry.example/runtime@sha256:QUALIFIED_MANIFEST_DIGEST \
  -f deploy/distribution/CreativeRuntime.Dockerfile -t your-creative-runtime .
docker run --rm --entrypoint oac-creative-check your-creative-runtime
```

For a local build, use a unique source-revision tag and verify its configuration ID before building. A bare `sha256:` configuration ID is not a registry image reference for Dockerfile `FROM`.

`OAC_RUNTIME_TOOL_ENV_FILE` points to the Runtime-owned tool environment containing browser paths for Playwright, HyperFrames, Puppeteer and Remotion. The image owns this file; Session preparation reads it using the existing explicit tool-environment contract. If an operator needs additional tool variables, create one combined private file and select it instead. Never put credentials into the image.

Run `oac-creative-check /workspace/outputs/creative-check` inside the prepared execution Environment to produce a screenshot and a one-second H.264 video. The command verifies browser startup, CJK font selection, FFmpeg and ffprobe, that `remotion`, `hyperframes` and their `npx` forms report the pinned versions offline, a short Remotion render with the preinstalled Chrome Headless Shell (also written as `remotion-check.mp4`), and, when the Codex Harness is present, `apply_patch` from an argument and from stdin. These are tool checks; qualify each Skill with its real scripts and inspect the resulting film separately. Browser processes run without Chromium's inner sandbox; the outer Runtime container or E2B VM remains the isolation boundary.

The E2B builder detects `/opt/oac-creative/install.sh` in the qualified image and runs its `--system-only` mode after extracting the Runtime payload. This restores Debian libraries and fonts that the `/opt` archive cannot carry, while reusing the same pinned browser and npm files. Use the existing [E2B build command](../e2b/README.md). The output receipt includes `creative_tools`. Build completion does not activate a deployment: select and qualify the immutable template through the existing Sandbox deployment workflow before directing user Sessions to it.

Browser/npm versions are pinned in `package-lock.json`. Debian packages follow the configured Bookworm security repositories; record the image digest and template build for release provenance.
