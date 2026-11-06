// Review readiness follows target status only: description edits never block a
// review, and a closed target is enough. Uses isolated data.
// Set PELLETS_REVIEW_UPGRADE_FROM=/path/to/older/pl to seed the fixture with an
// older release whose readiness required execution evidence; the current build
// must migrate that waiting review to ready without editing it.
const assert = require('node:assert/strict');
const fs = require('node:fs'), os = require('node:os'), path = require('node:path');
const {execFileSync, spawn} = require('node:child_process');
const {chromium} = require('playwright');
const repository = path.resolve(__dirname, '..');
const temporary = fs.mkdtempSync(path.join(os.tmpdir(), 'pellets-review-readiness-'));
const binary = path.join(temporary, 'pl');
const artifacts = process.env.PELLETS_BROWSER_ARTIFACTS || temporary;
const engine = 'chromium';
const legacy = process.env.PELLETS_REVIEW_UPGRADE_FROM;
let browser, server;
let cliBinary = legacy || binary;
const until = async (f, message) => {
  const end = Date.now() + 20000;
  while (Date.now() < end) { if (await f()) return; await new Promise(r => setTimeout(r, 50)); }
  throw Error(message);
};
(async () => {
  execFileSync('go', ['build', '-o', binary, './cmd/pl'], {cwd: repository});
  const fixture = path.join(temporary, 'review'); fs.mkdirSync(fixture);
  const git = (...args) => execFileSync('git', args, {cwd: fixture, encoding:'utf8'});
  const cli = (...args) => JSON.parse(execFileSync(cliBinary, ['--json', ...args], {cwd:fixture, encoding:'utf8'})).data;
  git('init', '-q'); cli('init-db');
  git('config', 'user.name', 'Test'); git('config', 'user.email', 'test@example.invalid'); git('config', 'commit.gpgSign', 'false');
  git('commit', '--allow-empty', '-qm', 'initial');
  const target = cli('add', 'Audit UI controls');
  const binding = JSON.parse(fs.readFileSync(path.join(fixture, '.git', 'pellets-database.json')));
  assert.ok(fs.realpathSync(path.resolve(fixture, '.git', binding.path)).startsWith(fs.realpathSync(fixture) + path.sep));
  const checkpoint = cli('add', 'Review selected changes', '--review-targets', target.id);
  cli('edit', target.id, '--description', 'Use isolated fixtures and preserve verification evidence.');
  // An agent finishes the target outside the server.
  cli('start', target.id); cli('close', target.id);
  if (legacy) {
    const before = cli('show', checkpoint.id);
    assert.equal(before.checkpoint.ready, false, 'The older release should require execution evidence');
    cliBinary = binary;
    const upgraded = cli('show', checkpoint.id);
    assert.equal(upgraded.checkpoint.ready, true, 'Migration did not unblock the closed review');
    assert.equal(upgraded.updated_at, before.updated_at, 'Migration edited the review');
    assert.deepEqual(upgraded.checkpoint.targets.map(t => t.selected_reference), before.checkpoint.targets.map(t => t.selected_reference));
    assert.equal('evidence' in upgraded.checkpoint.targets[0], false, 'Migrated targets still expose run evidence');
  }
  server = spawn(binary, ['server', '--port', '0', '--no-open'], {cwd:fixture});
  const origin = await new Promise((resolve,reject) => {
    let out='', errors='';
    server.stdout.on('data', b => {out+=b; if(out.includes('\n')) resolve(out.split('\n')[0].trim());});
    server.stderr.on('data', b => errors+=b);
    server.once('error', reject); server.once('exit', c => reject(Error(`Server ${c}: ${errors}`)));
  });
  browser = await chromium.launch({headless:true});
  const page = await browser.newPage({viewport:{width:1280,height:900}, deviceScaleFactor:1});
  const errors=[]; page.on('pageerror', e=>errors.push(e.message));
  const queue = origin + `/projects/${target.project}/tasks?status=all`;
  await page.goto(queue);
  const row=page.locator('#task-'+checkpoint.id);
  await until(async()=>await row.locator('.review-status').innerText()==='Ready','Closed target did not make the review ready');
  // Later notes on a closed target do not block or rewrite the review.
  const beforeEdit=cli('show',checkpoint.id);
  cli('edit',target.id,'--description','Later planning notes, added after implementation.');
  const afterEdit=cli('show',checkpoint.id);
  assert.equal(afterEdit.checkpoint.ready,true);
  assert.equal(afterEdit.updated_at,beforeEdit.updated_at,'Description edit rewrote review generation');
  assert.equal(afterEdit.checkpoint.targets[0].reason,'ready');
  assert.equal(afterEdit.checkpoint.targets[0].description,'Later planning notes, added after implementation.','Targets show the live description');
  await page.reload();
  await until(async()=>await row.locator('.review-status').innerText()==='Ready','Ready status lost on reload');
  assert.equal(await row.getByRole('link',{name:'Update scope',exact:true}).count(),0);
  // Reopening a target makes the review wait again; closing it restores Ready.
  cli('reopen',target.id);
  await until(async()=>await row.locator('.review-status').innerText()==='Waiting for 1 pellet','Reopened target did not block the review');
  cli('start',target.id); cli('close',target.id);
  await until(async()=>await row.locator('.review-status').innerText()==='Ready','Re-closed target did not restore readiness');
  for (const theme of ['light','dark','gruvbox-light','gruvbox-dark','icy']) {
    await page.locator('#theme-select').selectOption(theme,{force:true});
    for (const width of [1280,1092,390]) {
      await page.setViewportSize({width,height:900});
      const directory=path.join(artifacts,`${engine}-${theme}-${width}`); fs.mkdirSync(directory,{recursive:true});
      await page.mouse.move(0,0);
      const box=await row.boundingBox();
      assert.ok(box.x>=0 && box.x+box.width<=width+1,'Review row overflows');
      await page.screenshot({path:path.join(directory,'after.png'),clip:width===390?{x:0,y:90,width:390,height:400}:{x:170,y:90,width:width-170,height:660},animations:'disabled',caret:'hide'});
    }
  }
  await page.setViewportSize({width:1280,height:900});
  // The ready review is claimable like any pellet and closes without saving scope.
  const claimed=cli('start-next');
  assert.equal(claimed.pellet.id,checkpoint.id);
  await until(async()=>await row.locator('.review-status').innerText()==='Reviewing','Claimed review not labeled Reviewing');
  cli('close',checkpoint.id);
  await until(async()=>await row.locator('.review-status').innerText()==='Reviewed','Closed review not labeled Reviewed');
  assert.deepEqual(cli('show',checkpoint.id).checkpoint.targets.map(t=>t.selected_reference),[target.id]);
  assert.deepEqual(errors,[]);
  console.log(`PASS ${engine}: ${legacy?'upgrade unblocked the waiting review; ':''}description edits never block readiness, reopen waits, claim and close; 5 themes × 3 widths`);
})().catch(e=>{console.error(e);process.exitCode=1;}).finally(async()=>{
  await browser?.close();
  if(server?.exitCode===null){const exited=new Promise(r=>server.once('exit',r));server.kill('SIGINT');await exited;}
});
