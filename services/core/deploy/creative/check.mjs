#!/usr/bin/env node
import { existsSync } from 'node:fs';
import { mkdir, mkdtemp, readFile, rm, symlink, writeFile } from 'node:fs/promises';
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
run('ffmpeg', ['-version']);
run('ffprobe', ['-version']);
if (!run('fc-match', ['-f', '%{family}', ':lang=zh-cn']).includes('Noto')) throw new Error('CJK font unavailable');
const probeVideo = (path, width, height) => {
  const media = JSON.parse(run('ffprobe', ['-v', 'error', '-show_streams', '-of', 'json', path]));
  if (!media.streams.some(s => s.codec_name === 'h264' && s.width === width && s.height === height)) throw new Error(`Video verification failed: ${path}`);
};
if (output) {
  run('ffmpeg', ['-nostdin', '-y', '-loop', '1', '-i', resolve(output, 'creative-check.png'), '-t', '1', '-r', '24', '-c:v', 'libx264', '-pix_fmt', 'yuv420p', resolve(output, 'creative-check.mp4')]);
  probeVideo(resolve(output, 'creative-check.mp4'), 640, 360);
}

// Global CLIs must resolve from the image, never from a registry download.
const pinned = JSON.parse(await readFile('/opt/oac-creative/package.json', 'utf8')).dependencies;
const scratch = await mkdtemp(join(tmpdir(), 'oac-creative-check-'));
try {
  const bare = join(scratch, 'bare');
  await mkdir(bare);
  // `remotion --version` exits 1 after printing help; `remotion help` prints the CLI version and exits 0.
  for (const [command, args, version] of [['hyperframes', ['--version'], pinned.hyperframes], ['remotion', ['help'], pinned['@remotion/cli']]]) {
    for (const [binary, prefix] of [[command, []], ['npx', ['--no', '--', command]]]) {
      const text = run(binary, [...prefix, ...args], { cwd: bare, env: { ...process.env, npm_config_offline: 'true' } });
      if (!text.includes(version)) throw new Error(`${binary} ${command} does not report ${version}:\n${text.slice(-2000)}`);
    }
  }

  if (!existsSync(toolEnv.REMOTION_BROWSER_EXECUTABLE)) throw new Error('Remotion Chrome Headless Shell unavailable');
  const project = join(scratch, 'remotion');
  await mkdir(project);
  await symlink('/opt/oac-creative/node_modules', join(project, 'node_modules'));
  await writeFile(join(project, 'package.json'), '{"private":true}\n');
  await writeFile(join(project, 'index.js'), `import { AbsoluteFill, Composition, registerRoot } from 'remotion';
import { createElement as h } from 'react';
const Check = () => h(AbsoluteFill, { style: { background: '#172033', color: 'white', fontSize: 32, fontFamily: 'Noto Sans CJK SC' } }, '制作环境 Ready');
registerRoot(() => h(Composition, { id: 'Check', component: Check, durationInFrames: 6, fps: 6, width: 320, height: 180 }));
`);
  const film = output ? resolve(output, 'remotion-check.mp4') : join(project, 'remotion-check.mp4');
  run('remotion', ['render', 'index.js', 'Check', film, `--browser-executable=${toolEnv.REMOTION_BROWSER_EXECUTABLE}`, '--bundle-cache=false', '--concurrency=1', '--log=error'], { cwd: project });
  probeVideo(film, 320, 180);

  // apply_patch is Codex's own implementation, present whenever the Codex Harness is.
  if (existsSync('/usr/local/bin/codex')) {
    const patch = join(scratch, 'patch');
    await mkdir(patch);
    run('apply_patch', ['*** Begin Patch\n*** Add File: argument.txt\n+argument\n*** End Patch\n'], { cwd: patch });
    run('apply_patch', [], { cwd: patch, input: '*** Begin Patch\n*** Update File: argument.txt\n@@\n-argument\n+stdin\n*** End Patch\n' });
    if (await readFile(join(patch, 'argument.txt'), 'utf8') !== 'stdin\n') throw new Error('apply_patch verification failed');
  }
} finally { await rm(scratch, { recursive: true, force: true }); }
console.log(JSON.stringify({ ready: true, browser: chromium.executablePath(), remotion_browser: toolEnv.REMOTION_BROWSER_EXECUTABLE, apply_patch: existsSync('/usr/local/bin/apply_patch'), output: output ?? null }));
