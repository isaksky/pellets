// Real browser and production server. A review checkpoint is an ordinary
// claimable pellet: it is ready once its targets close, an agent claims it,
// adds follow-ups with the CLI, and closes it. No HTTP outcomes are mocked.
// NODE_PATH=/path/to/node_modules PLAYWRIGHT_CHANNEL=chrome node scripts/test-web-checkpoint-browser.cjs
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const {execFileSync, spawn} = require('node:child_process');
const {chromium} = require('playwright');

const repository = path.resolve(__dirname, '..');
const temporary = fs.mkdtempSync(path.join(os.tmpdir(), 'pellets-checkpoint-browser-'));
const artifacts = process.env.PELLETS_BROWSER_ARTIFACTS;
if (artifacts) fs.mkdirSync(artifacts, {recursive: true});
const binary = path.join(temporary, process.platform === 'win32' ? 'pl.exe' : 'pl');
let browser, server;
const until = async (predicate, message) => {
  const deadline = Date.now() + 15000;
  while (Date.now() < deadline) {
    if (await predicate()) return;
    await new Promise(resolve => setTimeout(resolve, 50));
  }
  throw new Error(message);
};
async function stopServer() {
  if (server && server.exitCode === null) {
    const exited = new Promise(resolve => server.once('exit', resolve));
    server.kill('SIGINT');
    await exited;
  }
}
async function startServer(root) {
  server = spawn(binary, ['server', '--port', '0', '--no-open'], {cwd: root});
  return new Promise((resolve, reject) => {
    let output = '', errors = '';
    const timeout = setTimeout(() => reject(new Error('Server readiness timeout: ' + errors)), 10000);
    server.stderr.on('data', chunk => { errors += chunk; });
    server.stdout.on('data', chunk => {
      output += chunk;
      if (output.includes('\n')) { clearTimeout(timeout); resolve(output.split('\n')[0].trim()); }
    });
    server.once('error', reject);
    server.once('exit', code => { clearTimeout(timeout); reject(new Error(`Server exited ${code}: ${errors}`)); });
  });
}

(async () => {
  execFileSync('go', ['build', '-o', binary, './cmd/pl'], {cwd: repository});
  browser = await chromium.launch({headless: true, ...(process.env.PLAYWRIGHT_CHANNEL ? {channel: process.env.PLAYWRIGHT_CHANNEL} : {})});
  const root = path.join(temporary, 'fixture');
  fs.mkdirSync(root);
  const git = (...args) => execFileSync('git', args, {cwd: root, encoding: 'utf8'});
  const cli = (...args) => JSON.parse(execFileSync(binary, ['--json', ...args], {cwd: root, encoding: 'utf8'})).data;
  git('init', '-q');
  git('config', 'user.name', 'Test');
  git('config', 'user.email', 'test@example.invalid');
  git('config', 'commit.gpgSign', 'false');
  git('commit', '--allow-empty', '-m', 'initial');
  cli('init-db');
  const first = cli('add', 'First implementation', '--group', 'Review <group>');
  const second = cli('add', 'Second implementation', '--group', 'Review <group>');
  const checkpoint = cli('add', 'Review selected implementation', '--review-targets', `${first.id},${second.id}`);
  assert.equal(checkpoint.kind, 'review_checkpoint');
  assert.equal(checkpoint.checkpoint.ready, false);
  let origin = await startServer(root);
  const page = await browser.newPage({viewport: {width: 1280, height: 900}});
  page.setDefaultTimeout(15000);
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.goto(origin + `/projects/${checkpoint.project}/tasks?status=all`);
  const reviewRow = page.locator('#task-' + checkpoint.id);
  const reviewStatus = reviewRow.locator('.review-status');
  const statusIs = async (label, message) => {
    try { await until(async () => await reviewStatus.innerText() === label, message); }
    catch (error) { throw new Error(`${message} (saw ${JSON.stringify(await reviewStatus.innerText())})`); }
  };
  await statusIs('Waiting for 2 pellets', 'Open targets did not block the review');
  // Target lifecycle changes refresh readiness live, without a reload.
  cli('start', first.id); cli('close', first.id);
  await statusIs('Waiting for 1 pellet', 'Closing one target did not refresh readiness');
  await reviewRow.locator('.review-disclosure > summary').click();
  const content = reviewRow.locator('.review-content');
  assert.match(await content.innerText(), /First implementation[\s\S]*Closed/);
  assert.match(await content.innerText(), /Second implementation[\s\S]*Waiting for completion/);
  assert.match(await content.innerText(), /adds follow-up pellets/);
  cli('defer', second.id);
  await statusIs('Waiting for 1 pellet', 'A deferred target must keep the review waiting');
  cli('reopen', second.id); cli('start', second.id); cli('close', second.id);
  await statusIs('Ready', 'Closed targets did not make the review ready');
  assert.equal(await reviewRow.locator('.review-disclosure').evaluate(el => el.open), true, 'Live readiness collapsed the scope disclosure');
  if (artifacts) await page.screenshot({path: path.join(artifacts, 'checkpoint-ready.png')});

  // The inspector shows readiness and the selected targets; it morphs in place.
  const inspectorPath = `/projects/${checkpoint.project}/tasks/${checkpoint.id}?status=all`;
  await page.goto(origin + inspectorPath);
  const inspector = page.locator('[data-inspector]');
  await inspector.waitFor();
  assert.match(await inspector.innerText(), /Review checkpoint\s+Ready · Every selected pellet is closed/);
  assert.match(await inspector.innerText(), /Selected targets/);
  assert.ok((await inspector.innerText()).includes(first.id) && (await inspector.innerText()).includes(second.id));
  assert.doesNotMatch(await inspector.innerText(), /Review outcome|Created follow-ups|Triage/);
  await page.evaluate(() => { window.checkpointInspector = document.querySelector('[data-inspector]'); });

  // An agent claims the ready review like any pellet, adds follow-ups after it,
  // and closes it. The browser follows each step.
  const claimed = cli('start-next');
  assert.equal(claimed.pellet.id, checkpoint.id, 'start-next must select the ready review');
  await page.goto(origin + `/projects/${checkpoint.project}/tasks?status=all`);
  await statusIs('Reviewing', 'Claimed review not labeled Reviewing');
  await reviewRow.locator('.review-disclosure > summary').click();
  assert.match(await reviewRow.locator('.review-content').innerText(), /Claimed by /);
  const followup = cli('add', 'Fix finding from review', '--after', checkpoint.id, '--group', 'Review <group>', '--request-id', 'review-finding-1');
  await until(async () => await page.locator('#task-' + followup.id).count() === 1, 'Follow-up did not appear live');
  const order = await page.locator('#queue-rows > article').evaluateAll(rows => rows.map(row => row.dataset.rowId));
  assert.equal(order.indexOf(followup.id), order.indexOf(checkpoint.id) + 1, 'Follow-up was not placed after the review');
  cli('close', checkpoint.id);
  await statusIs('Reviewed', 'Closed review not labeled Reviewed');
  await page.goto(origin + inspectorPath);
  await inspector.waitFor();
  await page.evaluate(() => document.dispatchEvent(new CustomEvent('pellets-refresh')));
  await page.waitForTimeout(300);
  assert.match(await inspector.innerText(), /Closed/);

  // Reconnecting to a restarted server keeps the same durable state.
  await stopServer(); origin = await startServer(root);
  await page.goto(origin + `/projects/${checkpoint.project}/tasks?status=all`);
  await statusIs('Reviewed', 'Restart lost the closed review');

  // Reopening starts a new generation and the review is ready again.
  const before = cli('show', checkpoint.id);
  cli('reopen', checkpoint.id);
  await statusIs('Ready', 'Reopened review with closed targets is not ready');
  await reviewRow.locator('.review-disclosure > summary').click();
  assert.match(await reviewRow.locator('.review-content').innerText(), /Generation \d+/);
  assert.equal(cli('show', checkpoint.id).status, 'open');
  assert.notEqual(before.status, 'open');

  // Narrow layouts keep the row, scope and inspector readable in every theme.
  for (const theme of ['gruvbox-light', 'gruvbox-dark', 'light', 'dark', 'icy']) {
    for (const width of [1280, 1092, 390]) {
      await page.setViewportSize({width, height: 900});
      await page.goto(origin + inspectorPath);
      await page.evaluate(theme => window.Workbench.applyTheme(theme), theme);
      await inspector.waitFor();
      assert.equal(await inspector.getAttribute('aria-modal'), 'true');
      assert.equal(await inspector.evaluate(el => el.scrollWidth <= el.clientWidth + 1), true, `Inspector overflows at ${theme} ${width}`);
      const box = await reviewRow.boundingBox();
      assert.ok(box.x >= 0 && box.x + box.width <= width + 1, `Review row overflows at ${theme} ${width}`);
      if (artifacts) await page.screenshot({path: path.join(artifacts, `checkpoint-${theme}-${width}.png`)});
    }
  }
  assert.deepEqual(errors, []);
  await page.close();
  await stopServer();
  console.log(`Checkpoint browser passed: readiness, live refresh, claim/follow-up/close, restart, reopen, narrow layout.${artifacts ? ` Artifacts: ${artifacts}` : ''}`);
})().catch(error => { console.error(error); process.exitCode = 1; }).finally(async () => {
  if (browser) await browser.close();
  await stopServer();
  fs.rmSync(temporary, {recursive: true, force: true});
});
