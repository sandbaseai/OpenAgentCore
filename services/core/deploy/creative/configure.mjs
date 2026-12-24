import { chromium } from 'playwright';
import { readdirSync, existsSync, writeFileSync } from 'node:fs';
// Harnesses consume explicit tool variables, not the daemon's ambient environment.
const browser = chromium.executablePath();
// `remotion browser ensure` stores Remotion's pinned Chrome Headless Shell here.
const shells = '/opt/oac-creative/node_modules/.remotion/chrome-headless-shell';
const remotionBrowsers = readdirSync(shells).flatMap(version => ['headless_shell', 'chrome-headless-shell']
  .map(name => `${shells}/${version}/linux64/chrome-headless-shell-linux64/${name}`).filter(path => existsSync(path)).slice(0, 1));
if (remotionBrowsers.length !== 1) throw new Error(`Expected one Remotion Chrome Headless Shell, found ${remotionBrowsers.length}`);
writeFileSync('/opt/oac-creative/tool-env.json', JSON.stringify({
  PLAYWRIGHT_BROWSERS_PATH: '/opt/oac-creative/browsers',
  HYPERFRAMES_BROWSER_PATH: browser,
  PUPPETEER_EXECUTABLE_PATH: browser,
  // Remotion reads no browser variable; pass it as --browser-executable or Config.setBrowserExecutable().
  REMOTION_BROWSER_EXECUTABLE: remotionBrowsers[0],
  HYPERFRAMES_NO_TELEMETRY: '1',
  HYPERFRAMES_NO_UPDATE_CHECK: '1',
  HYPERFRAMES_NO_AUTO_INSTALL: '1',
  HYPERFRAMES_SKIP_SKILLS: '1',
}) + '\n');
