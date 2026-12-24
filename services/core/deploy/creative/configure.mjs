import { chromium } from 'playwright';
import { accessSync, constants, readdirSync, writeFileSync } from 'node:fs';
// Harnesses consume explicit tool variables, not the daemon's ambient environment.
const browsers = '/opt/oac-creative/browsers';
const browser = chromium.executablePath();
// `playwright install chromium` also installs its pinned Chrome Headless Shell; install.sh verifies its digest.
const shells = readdirSync(browsers).filter(name => name.startsWith('chromium_headless_shell-'))
  .map(name => `${browsers}/${name}/chrome-headless-shell-linux64/chrome-headless-shell`);
if (shells.length !== 1) throw new Error(`Expected one Chrome Headless Shell, found ${shells.length}`);
accessSync(shells[0], constants.X_OK);
writeFileSync('/opt/oac-creative/tool-env.json', JSON.stringify({
  PLAYWRIGHT_BROWSERS_PATH: browsers,
  CHROME_HEADLESS_SHELL_PATH: shells[0],
  // HyperFrames pins Chrome Headless Shell; full Chrome lacks the BeginFrame capture it uses on Linux.
  HYPERFRAMES_BROWSER_PATH: shells[0],
  PUPPETEER_EXECUTABLE_PATH: browser,
  HYPERFRAMES_NO_TELEMETRY: '1',
  HYPERFRAMES_NO_UPDATE_CHECK: '1',
  HYPERFRAMES_NO_AUTO_INSTALL: '1',
  HYPERFRAMES_SKIP_SKILLS: '1',
}) + '\n');
