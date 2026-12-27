# Creative Runtime tools

Use this image for browser-based visual Skills. It adds Python with venv support, curl, ZIP tools, FFmpeg/ffprobe, Noto Latin/CJK/emoji fonts and a lockfile-pinned Playwright Chromium to a qualified Debian Bookworm Runtime. Skill-specific npm/Python packages remain project dependencies; this image does not choose their versions or install every Skill.

For video authoring it also provides these commands in `/usr/local/bin`, backed by `/opt/oac-creative`:

| Command | Source |
| --- | --- |
| `hyperframes` | `hyperframes` at the version in `package.json`, rendering with the Chrome Headless Shell below |
| `apply_patch` | A link to the Runtime's `codex` binary, which runs Codex's own `*** Begin Patch` … `*** End Patch` implementation from an argument or stdin; present only when the image contains the Codex Harness |

The image preinstalls only open-source tools. Remotion requires a paid company license for most organizations, so it is not included; a Skill that uses it installs it as a project dependency under its own license.

`npx hyperframes` runs the preinstalled command without a download. A versioned spec such as `npx hyperframes@0.8.30`, or a project that installs its own `hyperframes`, uses that project's version from the npm registry, which may differ from the global one; the image does not pre-populate the npm cache. The tool environment disables HyperFrames telemetry, update checks, background self-updates and skills notices.

`playwright install chromium` installs both Playwright's Chromium and the Chrome Headless Shell (Chrome for Testing) pinned by that Playwright release under `PLAYWRIGHT_BROWSERS_PATH`. `CHROME_HEADLESS_SHELL_PATH` and `HYPERFRAMES_BROWSER_PATH` point to the headless shell, which HyperFrames pins itself and needs for BeginFrame capture on Linux; `PUPPETEER_EXECUTABLE_PATH` points to the full Chromium. Playwright offers no hook for its downloaded archive, so `install.sh` fails unless a digest of every extracted file matches a pinned value. To recompute it after a Playwright upgrade, download `https://storage.googleapis.com/chrome-for-testing-public/VERSION/linux64/chrome-headless-shell-linux64.zip` for the `browserVersion` of `chromium-headless-shell` in `node_modules/playwright-core/browsers.json`, confirm its SHA-256 equals the file at `https://cdn.playwright.dev/builds/cft/VERSION/linux64/chrome-headless-shell-linux64.zip` that Playwright downloads, unzip it and run `cd chrome-headless-shell-linux64 && find . -type f | LC_ALL=C sort | xargs sha256sum | sha256sum`. For 149.0.7827.55 the archive SHA-256 is `410c9407d5de3fea80d9398666be06f2aa09154a3fa7b327dc254e336bb4c4b7`.

Build from the repository root with a qualified Linux amd64 Runtime image pinned by its registry manifest digest:

```sh
docker build --platform linux/amd64 \
  --build-arg RUNTIME_IMAGE=registry.example/runtime@sha256:QUALIFIED_MANIFEST_DIGEST \
  -f deploy/distribution/CreativeRuntime.Dockerfile -t your-creative-runtime .
docker run --rm --entrypoint oac-creative-check your-creative-runtime
```

For a local build, use a unique source-revision tag and verify its configuration ID before building. A bare `sha256:` configuration ID is not a registry image reference for Dockerfile `FROM`.

`OAC_RUNTIME_TOOL_ENV_FILE` points to the Runtime-owned tool environment containing browser paths for Playwright, Chrome Headless Shell, HyperFrames and Puppeteer. The image owns this file; Session preparation reads it using the existing explicit tool-environment contract. If an operator needs additional tool variables, create one combined private file and select it instead. Never put credentials into the image.

Run `oac-creative-check /workspace/outputs/creative-check` inside the prepared execution Environment to produce a screenshot and a one-second H.264 video. The command verifies browser startup, CJK font selection, FFmpeg and ffprobe, that the Chrome Headless Shell reports its version and renders `about:blank`, that `hyperframes` and `npx hyperframes` report the pinned version offline, a short HyperFrames render with the headless shell (also written as `hyperframes-check.mp4`), and, when the Codex Harness is present, `apply_patch` from an argument and from stdin. These are tool checks; qualify each Skill with its real scripts and inspect the resulting film separately. Browser processes run without Chromium's inner sandbox; the outer Runtime container or E2B VM remains the isolation boundary.

The E2B builder detects `/opt/oac-creative/install.sh` in the qualified image and runs its `--system-only` mode after extracting the Runtime payload. This restores Debian libraries and fonts that the `/opt` archive cannot carry, while reusing the same pinned browser and npm files. Use the existing [E2B build command](../e2b/README.md). The output receipt includes `creative_tools`. Build completion does not activate a deployment: select and qualify the immutable template through the existing Sandbox deployment workflow before directing user Sessions to it.

Browser/npm versions are pinned in `package-lock.json`. Debian packages follow the configured Bookworm security repositories; record the image digest and template build for release provenance.

### Blender without a display

The creative profile includes Blender 5.2.6 LTS for Linux x64 and blender-mcp-server 0.5.0.
Run `blender -b --factory-startup --python-exit-code 1 --python scene.py` for custom bpy scripts.
For MCP, register `/usr/local/bin/blender-mcp` as a stdio command in the client.
No server starts at boot. Use headless-capable tools with explicit `"transport":"headless"`.
Each call starts a fresh process. Pass an absolute `blend_file` to reuse a saved project.
For example, call `blender_render_still` with:

```json
{"transport":"headless","engine":"CYCLES","device":"cpu","samples":4,"resolution_x":256,"resolution_y":256,"output_path":"/tmp/preview.png"}
```

The wrapper disables the desktop bridge, asset downloads and MCP Python execution.
Outputs are restricted to `/environment/workspace`, `/workspace` and `/tmp`.
Use 4c8g for scenes that need more memory. Run `oac-creative-check` as the Runtime user
to verify MCP initialization, tool discovery and a CPU PNG render.
Refresh the Linux dependency lock in this directory with
`uv pip compile blender.in --python-version 3.11 --python-platform x86_64-unknown-linux-gnu --only-binary :all: --generate-hashes --no-header -o blender.lock`.
