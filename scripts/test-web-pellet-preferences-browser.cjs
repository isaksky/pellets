// Real disposable-server preference forms, persistence, refresh, keyboard and layout.
// Model and reasoning effort are free-text preferences for external orchestrators.
const assert=require('node:assert/strict'),fs=require('node:fs'),os=require('node:os'),path=require('node:path');
const {execFileSync,spawn}=require('node:child_process');const {chromium}=require('playwright');
const root=path.resolve(__dirname,'..'),tmp=fs.mkdtempSync(path.join(os.tmpdir(),'pellets-preferences-')),binary=path.join(tmp,'pl'),fixture=path.join(tmp,'fixture');
let server,browser,page;
async function until(fn){for(let i=0;i<100;i++){if(await fn())return;await new Promise(r=>setTimeout(r,100));}throw Error('condition timed out');}
(async()=>{
 execFileSync('go',['build','-o',binary,'./cmd/pl'],{cwd:root});fs.mkdirSync(fixture);execFileSync('git',['init','-q'],{cwd:fixture});
 const cli=(...args)=>JSON.parse(execFileSync(binary,['--json',...args],{cwd:fixture,encoding:'utf8'})).data;
 cli('init-db');
 const original=cli('add','Fixture','--model','unlisted-model','--reasoning-effort','custom-effort');
 server=spawn(binary,['server','--port','0','--no-open'],{cwd:fixture});
 const origin=await new Promise((resolve,reject)=>{let out='';server.stdout.on('data',d=>{out+=d;if(out.includes('\n'))resolve(out.trim())});server.on('error',reject)});
 browser=await chromium.launch({headless:true});page=await browser.newPage({viewport:{width:1280,height:900}});page.setDefaultTimeout(15000);
 await page.addInitScript(()=>{window.EventSource=undefined});
 const errors=[],modelRequests=[];page.on('pageerror',e=>errors.push(e.message));
 page.on('request',request=>{if(new URL(request.url()).pathname.startsWith('/models'))modelRequests.push(request.url());});
 const tasks=origin+'/projects/'+original.project+'/tasks';await page.goto(tasks);
 await page.locator('.create-popover > summary').click();const create=page.locator('.create-popover form');
 await create.locator('.pellet-create-options > summary').click();
 const createModel=create.getByRole('textbox',{name:'Model',exact:true}),createEffort=create.getByRole('textbox',{name:'Reasoning effort',exact:true});
 assert.equal(await createModel.getAttribute('placeholder'),'Agent default');
 assert.equal(await createEffort.getAttribute('placeholder'),'Agent default');
 await createModel.fill('claude-opus-5-5');await createEffort.fill('high');
 await create.locator('[name=title]').fill('Browser preference');await create.getByRole('button',{name:'Create pellet',exact:true}).click();
 await until(()=>cli('list').some(p=>p.title==='Browser preference'));const created=cli('list').find(p=>p.title==='Browser preference');assert.equal(created.model,'claude-opus-5-5');assert.equal(created.reasoning_effort,'high');
 // Clearing a field stores no preference; the other field is unchanged.
 await page.goto(tasks+'/'+created.id);const edit=page.locator('form.record-edit');await edit.waitFor();
 assert.equal(await edit.locator('[name=model]').inputValue(),'claude-opus-5-5');
 await edit.locator('[name=model]').fill('');await page.getByRole('button',{name:'Save changes',exact:true}).click();await until(()=>!cli('show',created.id).model);
 assert.equal(cli('show',created.id).reasoning_effort,'high');
 // Arbitrary identifiers round-trip, and an unsaved draft survives a live refresh.
 await page.goto(tasks+'/'+original.id);await edit.waitFor();assert.equal(await edit.locator('[name=model]').inputValue(),'unlisted-model');assert.equal(await edit.locator('[name=reasoning_effort]').inputValue(),'custom-effort');
 await edit.locator('[name=reasoning_effort]').fill('xhigh');
 await page.evaluate(()=>document.dispatchEvent(new CustomEvent('pellets-refresh')));await page.waitForTimeout(400);
 assert.equal(await edit.locator('[name=reasoning_effort]').inputValue(),'xhigh','Live refresh replaced an unsaved preference');
 await page.getByRole('button',{name:'Save changes',exact:true}).click();await until(()=>cli('show',original.id).reasoning_effort==='xhigh');
 assert.equal(cli('show',original.id).model,'unlisted-model');
 for(const theme of ['light','dark','gruvbox-light','gruvbox-dark','icy']){
  for(const width of [1280,1092,390]){
   await page.goto(tasks+'/'+original.id);await page.evaluate(theme=>window.Workbench.applyTheme(theme),theme);await page.setViewportSize({width,height:900});await edit.waitFor();
   for(const label of ['Model','Reasoning effort']){
    const field=edit.getByRole('textbox',{name:label,exact:true});await field.focus();const box=await field.boundingBox();assert.ok(box.x>=0&&box.x+box.width<=width+1,`${theme} ${width} ${label} clipped`);
   }
   await page.screenshot({path:path.join(tmp,`${theme}-${width}-edit.png`)});
   await page.goto(tasks);await page.evaluate(theme=>window.Workbench.applyTheme(theme),theme);await page.locator('.create-popover > summary').click();await create.locator('.pellet-create-options > summary').click();await createModel.focus();await page.screenshot({path:path.join(tmp,`${theme}-${width}-create.png`)});
   assert.equal(await create.evaluate(el=>el.scrollWidth<=el.clientWidth+1),true,'creation form overflows');
  }
 }
 // Checkpoint creation carries the same preferences.
 await page.setViewportSize({width:1280,height:900});await page.goto(tasks);
 await page.locator('#row-menu-'+original.id+' > summary').click();
 await page.locator('#task-'+original.id+' [data-checkpoint-select]').check();await page.keyboard.press('Escape');const checkpoint=page.locator('[data-checkpoint-form]');
 await checkpoint.locator('[name=model]').fill('gpt-6.1-sol');await checkpoint.locator('[name=reasoning_effort]').fill('medium');
 await page.evaluate(()=>document.dispatchEvent(new CustomEvent('pellets-refresh')));await page.waitForTimeout(400);
 assert.equal(await checkpoint.locator('[name=model]').inputValue(),'gpt-6.1-sol','Live refresh replaced the checkpoint model draft');
 await checkpoint.getByRole('button',{name:'Insert review checkpoint',exact:true}).click();await until(()=>cli('list').some(p=>p.kind==='review_checkpoint'));
 const review=cli('list').find(p=>p.kind==='review_checkpoint');assert.equal(review.model,'gpt-6.1-sol');assert.equal(review.reasoning_effort,'medium');
 assert.deepEqual(modelRequests,[],'The server has no model catalog to query');
 assert.deepEqual(errors,[]);console.log(`PASS chromium pellet preferences; artifacts ${tmp}`);
})().catch(async e=>{console.error(e);console.error('Artifacts:',tmp);if(page){await page.screenshot({path:path.join(tmp,'failure.png')});}process.exitCode=1}).finally(async()=>{await browser?.close();if(server&&server.exitCode===null){const done=new Promise(r=>server.once('exit',r));server.kill('SIGINT');await done;}});
