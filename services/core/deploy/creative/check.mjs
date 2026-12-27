#!/usr/bin/env node
import { accessSync, constants } from 'node:fs';
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { spawnSync } from 'node:child_process';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';

const toolEnv = JSON.parse(await readFile('/opt/oac-creative/tool-env.json', 'utf8'));
Object.assign(process.env, toolEnv);
const { chromium } = await import('playwright');
const output = process.argv[2];
if (output && !output.startsWith('/')) throw new Error('Use an absolute output directory');
const browser = await chromium.launch({ headless: true, args: ['--no-sandbox'] });
try {
  const page = await browser.newPage({ viewport: { width: 640, height: 360 } });
  await page.setContent('<html lang="zh-CN"><meta charset="utf-8"><style>body{font-family:"Noto Sans CJK SC",sans-serif;background:#172033;color:white}h1{font-size:40px}</style><h1>制作环境 Ready</h1><canvas width="100" height="100"></canvas><script>const c=document.querySelector("canvas");c.getContext("2d").fillRect(5,5,90,90)</script>');
  await page.evaluate(() => document.fonts.ready);
  if (output) {
    await mkdir(output, { recursive: true });
    await page.screenshot({ path: resolve(output, 'creative-check.png') });
  }
} finally { await browser.close(); }
const run = (command, args, options = {}) => {
  const result = spawnSync(command, args, { encoding: 'utf8', ...options });
  if (result.status !== 0) throw new Error(`${command} check failed:\n${(result.stderr || result.stdout)?.slice(-8000) || result.error?.message || 'unknown process failure'}`);
  return result.stdout;
};
// Matches install.sh, which tests the same paths with `[ -x ]`.
const executable = path => { try { accessSync(path, constants.X_OK); return true; } catch { return false; } };
run('ffmpeg', ['-version']);
run('ffprobe', ['-version']);
if (!run('blender', ['--version']).startsWith('Blender 5.2.6')) throw new Error('Unexpected Blender version');
run('/opt/oac-creative/mcp/bin/python', ['/opt/oac-creative/check_blender.py'], { timeout: 120000 });
if (!run('fc-match', ['-f', '%{family}', ':lang=zh-cn']).includes('Noto')) throw new Error('CJK font unavailable');
const probeVideo = (path, width, height) => {
  const media = JSON.parse(run('ffprobe', ['-v', 'error', '-show_streams', '-of', 'json', path]));
  if (!media.streams.some(s => s.codec_name === 'h264' && s.width === width && s.height === height)) throw new Error(`Video verification failed: ${path}`);
};
if (output) {
  run('ffmpeg', ['-nostdin', '-y', '-loop', '1', '-i', resolve(output, 'creative-check.png'), '-t', '1', '-r', '24', '-c:v', 'libx264', '-pix_fmt', 'yuv420p', resolve(output, 'creative-check.mp4')]);
  probeVideo(resolve(output, 'creative-check.mp4'), 640, 360);
}

const shell = toolEnv.CHROME_HEADLESS_SHELL_PATH;
if (!executable(shell)) throw new Error(`Chrome Headless Shell unavailable: ${shell}`);
const shellVersion = run(shell, ['--version']).trim();
if (!run(shell, ['--no-sandbox', '--dump-dom', 'about:blank']).includes('<body></body>')) throw new Error('Chrome Headless Shell did not render about:blank');

// Global CLIs must resolve from the image, never from a registry download.
const pinned = JSON.parse(await readFile('/opt/oac-creative/package.json', 'utf8')).dependencies;
if (!executable('/usr/local/bin/hyperframes')) throw new Error('hyperframes unavailable');
const scratch = await mkdtemp(join(tmpdir(), 'oac-creative-check-'));
let captureMode = null;
try {
  const bare = join(scratch, 'bare');
  await mkdir(bare);
  for (const [binary, prefix] of [['hyperframes', []], ['npx', ['--no', '--', 'hyperframes']]]) {
    const text = run(binary, [...prefix, '--version'], { cwd: bare, env: { ...process.env, npm_config_offline: 'true' } });
    if (!text.includes(pinned.hyperframes)) throw new Error(`${binary} hyperframes does not report ${pinned.hyperframes}:\n${text.slice(-2000)}`);
  }

  // A one-second composition rendered by HyperFrames with the Chrome Headless Shell from HYPERFRAMES_BROWSER_PATH.
  const project = join(scratch, 'hyperframes');
  await mkdir(project);
  await writeFile(join(project, 'index.html'), '<!doctype html><html lang="zh-CN"><meta charset="utf-8"><style>html,body{margin:0;width:320px;height:180px;background:#172033;color:white;font:32px "Noto Sans CJK SC",sans-serif}</style><div id="root" data-composition-id="main" data-no-timeline data-start="0" data-duration="1" data-width="320" data-height="180"><h1 class="clip" data-start="0" data-duration="1" data-track-index="0">制作环境 Ready</h1></div></html>\n');
  const film = output ? resolve(output, 'hyperframes-check.mp4') : join(project, 'hyperframes-check.mp4');
  const log = run('hyperframes', ['render', '-o', film, '--fps', '6'], { cwd: project });
  captureMode = log.match(/(\w+) capture ·/)?.[1] ?? null;
  probeVideo(film, 320, 180);

  // apply_patch is Codex's own implementation, present whenever the Codex Harness is.
  if (executable('/usr/local/bin/codex')) {
    if (!executable('/usr/local/bin/apply_patch')) throw new Error('apply_patch unavailable');
    const patch = join(scratch, 'patch');
    await mkdir(patch);
    run('apply_patch', ['*** Begin Patch\n*** Add File: argument.txt\n+argument\n*** End Patch\n'], { cwd: patch });
    run('apply_patch', [], { cwd: patch, input: '*** Begin Patch\n*** Update File: argument.txt\n@@\n-argument\n+stdin\n*** End Patch\n' });
    if (await readFile(join(patch, 'argument.txt'), 'utf8') !== 'stdin\n') throw new Error('apply_patch verification failed');
  }
} finally { await rm(scratch, { recursive: true, force: true }); }
console.log(JSON.stringify({ ready: true, browser: chromium.executablePath(), headless_shell: shell, headless_shell_version: shellVersion, hyperframes_capture: captureMode, apply_patch: executable('/usr/local/bin/apply_patch'), output: output ?? null }));
