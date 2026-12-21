import {createServer} from 'node:http';
import {readFileSync, mkdtempSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
// Run from a disposable built frontend directory. TMPDIR and its contents
// belong to the calling test job. Do not reuse a personal Chrome profile.
const profile = mkdtempSync(join(tmpdir(), 'wb-console-'));
import {spawn} from 'node:child_process';
import {once} from 'node:events';
const payload = String.raw`<script>
const nativeFetch=window.fetch.bind(window);
const report = line => nativeFetch('/report/'+line);
const delay = ms => new Promise(resolve => setTimeout(resolve, ms));
const waitUntil = async (check, name) => {
 for (let i=0; i<120; i++) { if (check()) return; await delay(50); }
 throw Error(name);
};
let finished=false;
const finish = async tag => { if(!finished){ finished = true; await report(tag); } };
window.onerror=()=>{finish('fail-page-exception')};
window.onunhandledrejection=()=>{finish('fail-unhandled')};
const json = (body, status=200, extra={}) => new Response(JSON.stringify(body), {status,headers:{'Content-Type':'application/json',...extra}});
let configReads=0, accountReads=0, groupReads=0, unlock=0, logCalls=0, stale=null, late=null, aborts=0, blocked=0, identity=1, captureReads=0;
let batchWrites=0, patchWrites=0, detailReads=0, unknownReads=0, statusReads=0, modelReads=0, optionReads=0;
let batchApplied=false, raccoonLabel='fixture-raccoon';
let configFailed=false, configWrites=0, growthValue=16, minBalance=7, unknownGrowth=false, holdConfig=false, releaseConfig=null;
const raccoonID='rc_0123456789abcdef0123456789abcdef';
const browserAccounts=()=>[
 {provider:'fixture',account_id:'synthetic',name:'fixture-readonly',access_token:'DO_NOT_DISPLAY_UNKNOWN_SECRET'},
 ...['one','two','three'].map((part,i)=>({provider:'workbuddy',account_id:'browser-'+part,name:'fixture-wb-'+part,
   enabled:!(batchApplied&&i===0),disabled:batchApplied&&i===0,region:'cn',groups:['default'],in_flight:0})),
 {provider:'codearts',account_id:'browser-one',name:'fixture-ca-shared',enabled:true,availability:'available',state:'ready',groups:[],in_flight:0,capabilities:{actions:['disable']}},
 {provider:'raccoon',account_id:raccoonID,name:raccoonLabel,label:raccoonLabel,label_revision:'synthetic-label-v1',
   enabled:true,region:'cn',groups:['default'],in_flight:0,balance:10,effective_credits:10,
   capabilities:{actions:['enable','disable','groups','delete','label']}}
];
let proxyRules={accounts_per_node:3,slot_budget_rpm:137},proxyWrites=0,proxyReads=0;
window.fetch=async (path, opts={})=>{
 const url = new URL(path,location.href), p=url.pathname, q=url.searchParams;
 if(p==='/admin/unlock'){unlock++; identity=2; return json({ok:true});}
 const method=(opts.method||'GET').toUpperCase();
 if(p==='/admin/reqproxy/config'&&method==='GET'){
   proxyReads++;
   return json({enabled:true,rules:proxyRules,subscriptions:0,manual_nodes:1,slots:1,bindings:3,bindings_by_provider:{workbuddy:2,raccoon:1}});
 }
 if(p==='/admin/reqproxy/rules/preview'&&method==='POST'){
   const {rules}=JSON.parse(opts.body);
   if(!rules.separate_provider_counts||rules.slot_budget_rpm!==137)return json({error:'bad quota preview'},400);
   return json({total:1,qualified:1,regions:{cn:1},shared_per_node:{cn:3},shared_per_node_by_provider:{workbuddy:{cn:2},raccoon:{cn:1}}});
 }
 if(p==='/admin/reqproxy/config'&&method==='PUT'){
   proxyWrites++;
   proxyRules=JSON.parse(opts.body).rules;
   return json({ok:true},200,{'X-WorkBuddy-Management-Commit':'committed'});
 }
 if(p.startsWith('/admin/reqproxy/')&&method==='GET')return json({data:[]});
 if(p==='/admin/config'&&method==='POST'){
   configWrites++;const body=JSON.parse(opts.body);
   if(JSON.stringify(body)===JSON.stringify({autoenroll:{min_balance:12}})){
     if(holdConfig)await new Promise(resolve=>{releaseConfig=resolve;});
     minBalance=12;
     return json({ok:true,updated:{autoenroll_limits:{min_balance:minBalance}}},200,{'X-WorkBuddy-Management-Commit':'committed'});
   }
   if(Object.keys(body).length===1&&[24,32].includes(body.growth_concurrency)){
     growthValue=body.growth_concurrency;
     return json({ok:true,updated:{growth_concurrency:growthValue}},200,{'X-WorkBuddy-Management-Commit':unknownGrowth?'unknown':'committed'});
   }
   blocked++;return json({error:'unexpected_synthetic_config'},400);
 }
 if(p==='/admin/accounts/batch'&&method==='POST'){
   batchWrites++; const body=JSON.parse(opts.body);
   const ids=(body.accounts||[]).map(ref=>ref.provider+'/'+ref.account_id);
   if(body.action!=='disable'||JSON.stringify(ids)!==JSON.stringify(['workbuddy/browser-one','codearts/browser-one','workbuddy/browser-three'])){
     blocked++;return json({error:'unexpected_synthetic_batch'},400);
   }
   batchApplied=true;
   return json({stop:true,results:body.accounts.map((ref,i)=>({...ref,status:['success','failed','skipped'][i],
     detail:['synthetic saved','account_store_unavailable','batch_stopped'][i],code:['','account_store_unavailable','batch_stopped'][i],retryable:i>0}))},
     200,{'X-WorkBuddy-Management-Commit':'committed'});
 }
 if(p==='/admin/accounts/raccoon/'+raccoonID&&method==='PATCH'){
   patchWrites++;const body=JSON.parse(opts.body);
   if(body.label!=='fixture-raccoon-updated'||body.label_revision!=='synthetic-label-v1'||Object.keys(body).length!==2){
     blocked++;return json({error:'unexpected_synthetic_patch'},400);
   }
   // The action committed but the final projection failed. This is the WT-06
   // Raccoon readback receipt, not an invitation to replay the label write.
   raccoonLabel=body.label;
   return json({error:{code:'account_store_unavailable',message:'synthetic readback failure'},
     completed_actions:['label'],failed_action:'readback',partial:true},503,{'X-WorkBuddy-Management-Commit':'unknown'});
 }
 if(method!=='GET') {blocked++;return json({},405);}
 if(p.startsWith('/admin/accounts/fixture/')){unknownReads++;return json({},404);}
 if(p==='/admin/accounts/raccoon/'+raccoonID){
   detailReads++;const account=browserAccounts().find(a=>a.provider==='raccoon');return json({account,details:account});
 }
 if(p==='/status') {statusReads++;return json({accounts:[],metrics:{},total:0,healthy:0,cooling:0,disabled:0});}
 if(p==='/admin/models'){modelReads++;return json({data:batchApplied?[{id:'fixture/native/model'}]:[{id:'mock-one'},{id:'fixture/native/model'}]});}
 if(p==='/admin/playground/options'){optionReads++;return json({groups:[],accounts:[]});}
 if(p==='/admin/config') {
   configReads++;
   if(configFailed)return json({error:'synthetic_config_read_failed'},500);
   return json({schedule:{checkin_hours:[9,21],travel_hours:[8],activity_hours:[10],keepalive_hours:[22]},features:{},
     autoenroll:{min_balance:minBalance,consecutive_fails:15,retry_delay_seconds:5},growth_concurrency:growthValue,
     max_request_body:{mb:8,min_mb:1,max_mb:128,default_mb:8}});
 }
 if(p==='/admin/account/sms/auto-enroll')return json({running:false,config_busy:false,held:0,logs:[]});
 if(p==='/admin/growth/jobs')return json({jobs:[]});
 if(p==='/admin/growth/ledger')return json({accounts:[],total_accounts:0,done_accounts:0,partial_accounts:0,not_started:0,total_credit:0,total_energy:0});
 if(p==='/admin/school/status')return json({in_period_accounts:0,accounts:[]});
 if(p==='/admin/accounts'){
   accountReads++;
   return json({accounts:browserAccounts(),providers:{workbuddy:{enabled:true,available:true},codearts:{configured:true,available:true},raccoon:{configured:true,available:true}}});
 }
 if(p==='/admin/groups'){groupReads++;return json({groups:[{name:'default',region:'all'}],data:[]});}
 if(p.includes('capture'))captureReads++;
 if(p!=='/requests')return json({data:[],enabled:false});
 if(q.get('limit')!=='500')return json({data:[],summary:{requests:0}});
 logCalls++; const id=q.get('id')||'first';
 const row={id,created_at:Number(q.get('until'))-1,status:200,model:'identity'+identity+'-'+id,route:'/v1/messages'};
 if(id==='slow'||id==='leave') {
   opts.signal.addEventListener('abort',()=>aborts++);
   return new Promise(resolve=>{if(id==='slow') stale=()=>resolve(json({error:'old'},401)); else late=()=>resolve(json({data:[row]}));});
 }
 if(id==='auth' && !unlock)return json({error:'expired'},401);
 return json(identity===1?{data:[row]}:{data:[row],summary:{requests:1}});
};
const findInput=()=>document.querySelector('input[placeholder="请求 ID 精确匹配"]');
const pwd=()=>document.querySelector('input[placeholder="输入管理员密钥"]');
const contains=s=>document.body.innerText.includes(s);
const visible=el=>!!el&&el.getClientRects().length>0;
const button=(root,text)=>[...root.querySelectorAll('button')].find(el=>visible(el)&&el.innerText.replace(/\s/g,'')===text.replace(/\s/g,''));
const accountRow=name=>[...document.querySelectorAll('.account-table-card .ant-table-row')].find(row=>row.innerText.includes(name));
function change(el,value){
 Object.getOwnPropertyDescriptor(HTMLInputElement.prototype,'value').set.call(el,value);
 el.dispatchEvent(new Event('input',{bubbles:true}));
}
async function run(){
 await waitUntil(()=>findInput()&&contains('identity1-first'),'initial-log');
 await report('ok-legacy-log');
 change(findInput(),'slow');
 await waitUntil(()=>stale,'start-slow');
 change(findInput(),'winner');
 await waitUntil(()=>contains('identity1-winner'),'new-result');
 stale(); await delay(220);
 if(aborts<1||contains('控制台验证')||!contains('identity1-winner'))throw Error('stale-401');
 await report('ok-filter-and-stale-401');
 change(findInput(),'auth'); await waitUntil(()=>pwd()&&contains('控制台验证'),'lock');
 await delay(220);const before=logCalls, captures=captureReads;
 change(pwd(),'partial'); await delay(350);
 if(logCalls!==before||captures!==captureReads||unlock||contains('identity1-winner')) throw Error('locked-read');
 await report('ok-locked-no-log-reads');
 const submit=[...document.querySelectorAll('.ant-modal button')].find(x=>x.innerText.replace(/\s/g,'')==='解锁');
 if(!submit)throw Error('unlock-button');
 submit.click();
 await waitUntil(()=>contains('identity2-first')&&!contains('控制台验证')&&findInput()?.value==='','re-auth');
 if(contains('identity1-')||unlock!==1)throw Error('old-identity');
 await report('ok-new-identity');
 change(findInput(),'leave');await waitUntil(()=>late,'leave-load');
 const count=aborts;location.hash='#/dashboard';
 await waitUntil(()=>!findInput()&&aborts>count,'unmount');
 late();await delay(220);
 if(blocked||contains('identity2-leave'))throw Error('late-result-or-write');
 await report('ok-navigation-and-cancel');
 location.hash='#/settings';
 const checkin=()=>document.querySelector('input[placeholder="9,21"]');
 await waitUntil(()=>checkin()?.value==='9,21','schedule-baseline');
 change(checkin(),'6,14');
 const cfgBefore=configReads;
 document.querySelector('[aria-label="刷新控制台"]').click();
 await waitUntil(()=>configReads>cfgBefore,'refresh-config');
 await delay(250);
 if(checkin()?.value!=='6,14')throw Error('refresh-overwrote-draft');
 await report('ok-settings-draft');
 location.hash='#/pool';
 await waitUntil(()=>contains('fixture-readonly')&&groupReads>0,'readonly-account');
 const beforeAccounts=accountReads,beforeGroups=groupReads;
 document.querySelector('[aria-label="刷新控制台"]').click();
 await waitUntil(()=>accountReads>beforeAccounts&&groupReads>beforeGroups,'refresh-accounts');
 await delay(200);
 if(blocked||!contains('fixture-readonly'))throw Error('account-readback');
 const readonly=accountRow('fixture-readonly');
 if(!readonly||!readonly.querySelector('input[type="checkbox"]')?.disabled||[...readonly.querySelectorAll('button')].some(el=>!el.disabled)
   ||!contains('fixture（只读）')||!contains('不可选择或操作')||contains('DO_NOT_DISPLAY_UNKNOWN_SECRET'))throw Error('unknown-provider-grant');
 readonly.querySelector('input[type="checkbox"]').click();
 if(document.querySelector('.account-batch-bar')||unknownReads)throw Error('unknown-provider-selected');
 await report('ok-unknown-provider-readonly');
 for(const [index,name] of ['fixture-wb-one','fixture-ca-shared','fixture-wb-three'].entries()){
   const checkbox=accountRow(name)?.querySelector('input[type="checkbox"]');
   if(!checkbox||checkbox.disabled)throw Error('legacy-account-capability');checkbox.click();
   await waitUntil(()=>document.querySelector('.account-batch-bar')?.innerText.includes('已选择 '+(index+1)+' 个账号'),'batch-selection-step');
 }
 await waitUntil(()=>document.querySelector('.account-batch-bar')?.innerText.includes('已选择 3 个账号'),'batch-selection');
 const execute=button(document.querySelector('.account-batch-bar'),'停用');
 if(!execute||execute.disabled)throw Error('batch-disable-button');execute.click();
 await waitUntil(()=>button(document,'确认执行'),'batch-confirm');
 const beforeBatch={accounts:accountReads,groups:groupReads,status:statusReads,logs:logCalls};
 button(document,'确认执行').click();
 await waitUntil(()=>batchWrites===1&&contains('成功 1')&&contains('失败 1')&&contains('未执行 1')&&contains('业务仅部分完成'),'partial-batch-receipt');
 await waitUntil(()=>accountReads>beforeBatch.accounts&&groupReads>beforeBatch.groups&&statusReads>beforeBatch.status&&accountRow('fixture-wb-one')?.innerText.includes('已停用'),'batch-readback');
 if(!accountRow('fixture-ca-shared')?.innerText.includes('可用')||!accountRow('fixture-wb-two')?.innerText.includes('可用')||!accountRow('fixture-wb-three')?.innerText.includes('可用')
   ||!contains('服务端已停止批次，此项未执行')||!contains('管理提交已确认（committed）'))throw Error('partial-batch-outcome');
 await delay(350);
 if(batchWrites!==1||patchWrites||blocked||logCalls!==beforeBatch.logs)throw Error('batch-write-replayed');
 await report('ok-partial-batch-and-readback');
 const resultDrawer=[...document.querySelectorAll('.ant-drawer-open')].find(el=>el.innerText.includes('停用操作结果'));
 if(!resultDrawer)throw Error('batch-result-drawer');resultDrawer.querySelector('.ant-drawer-close').click();
 await waitUntil(()=>![...document.querySelectorAll('.ant-drawer-open')].some(el=>el.innerText.includes('停用操作结果')),'batch-result-close');
 const rcRow=accountRow('fixture-raccoon');const rcName=button(rcRow,'fixture-raccoon');
 if(!rcName||rcName.disabled)throw Error('raccoon-details-button');rcName.click();
 await waitUntil(()=>detailReads>0&&button(document,'更新小浣熊授权 / 备注'),'raccoon-details');
 button(document,'更新小浣熊授权 / 备注').click();
 await waitUntil(()=>document.querySelector('input[aria-label="小浣熊账号备注"]'),'raccoon-label');
 change(document.querySelector('input[aria-label="小浣熊账号备注"]'),'fixture-raccoon-updated');
 const beforePatch={accounts:accountReads,details:detailReads,status:statusReads,groups:groupReads,models:modelReads,logs:logCalls};
 const save=button(document,'保存备注');if(!save||save.disabled)throw Error('raccoon-save-button');save.click();
 await waitUntil(()=>patchWrites===1&&contains('已完成：label')&&contains('失败步骤：readback')&&contains('管理提交结果未知'),'partial-patch-receipt');
 await waitUntil(()=>accountReads>beforePatch.accounts&&detailReads>beforePatch.details&&statusReads>beforePatch.status&&accountRow('fixture-raccoon-updated'),'partial-patch-readback');
 await delay(350);
 if(batchWrites!==1||patchWrites!==1||blocked||unknownReads||groupReads!==beforePatch.groups||modelReads!==beforePatch.models||logCalls!==beforePatch.logs)throw Error('partial-patch-unsafe-refresh');
 await report('ok-non-2xx-prefix-and-safe-readback');
 const beforeCatalog={models:modelReads,options:optionReads};location.hash='#/playground';
 await waitUntil(()=>modelReads>beforeCatalog.models&&optionReads>beforeCatalog.options,'derived-catalog-invalidation');
 await delay(200);
 if(batchWrites!==1||patchWrites!==1||blocked||unknownReads)throw Error('navigation-replayed-write');
 await report('ok-derived-model-and-route-readback');
 configFailed=true;location.hash='#/auto-enroll';
 await waitUntil(()=>button(document,'任务保护设置'),'advanced-page');
 const failedRead=configReads;document.querySelector('[aria-label="刷新控制台"]').click();
 await waitUntil(()=>configReads>failedRead&&contains('配置快照不可用'),'advanced-read-failed');
 if(!button(document,'任务保护设置').disabled||!button(document,'项目与取号设置').disabled)throw Error('advanced-open-without-config');
 button(document,'任务保护设置').click();await delay(100);
 if(document.querySelector('.ant-drawer-open #min_balance')||configWrites)throw Error('advanced-failed-read-write');
 configFailed=false;const restoredRead=configReads;document.querySelector('[aria-label="刷新控制台"]').click();
 await waitUntil(()=>configReads>restoredRead&&!button(document,'任务保护设置').disabled,'advanced-read-restored');
 button(document,'任务保护设置').click();
 await waitUntil(()=>Number(document.querySelector('.ant-drawer-open #min_balance')?.value)===7,'advanced-real-baseline');
 change(document.querySelector('.ant-drawer-open #min_balance'),'12');
 configFailed=true;const staleRead=configReads;document.querySelector('[aria-label="刷新控制台"]').click();
 await waitUntil(()=>configReads>staleRead&&button(document,'保存高级设置')?.disabled,'advanced-draft-read-failed');
 if(Number(document.querySelector('.ant-drawer-open #min_balance')?.value)!==12)throw Error('advanced-failed-read-erased-draft');
 button(document,'保存高级设置').click();await delay(100);
 if(configWrites)throw Error('advanced-stale-write');
 configFailed=false;document.querySelector('[aria-label="刷新控制台"]').click();
 await waitUntil(()=>button(document,'保存高级设置')&&!button(document,'保存高级设置').disabled,'advanced-draft-restored');
 holdConfig=true;button(document,'保存高级设置').click();
 await waitUntil(()=>configWrites===1&&releaseConfig,'advanced-write-admitted');
 button(document,'保存高级设置').click();
 const growthToggle=[...document.querySelectorAll('.enroll-page label')].find(el=>el.innerText.includes('成功后执行'))?.querySelector('input');
 if(!growthToggle)throw Error('advanced-shared-config-control');growthToggle.click();
 await delay(120);
 if(configWrites!==1)throw Error('advanced-shared-config-busy');
 releaseConfig();holdConfig=false;
 await waitUntil(()=>!document.querySelector('.ant-drawer-open #min_balance')&&minBalance===12,'advanced-restored-save');
 await report('ok-advanced-config-read-and-shared-save-guard');
 configFailed=true;location.hash='#/growth';
 const growthInput=()=>document.querySelector('[aria-label="成长任务并发数量"]');
 await waitUntil(()=>growthInput()&&contains('读取成长并发设置失败'),'growth-initial-read-failed');
 if(!growthInput().disabled||!button(document,'保存成长并发').disabled)throw Error('growth-write-without-snapshot');
 button(document,'保存成长并发').click();await delay(100);
 if(configWrites!==1)throw Error('growth-initial-failure-write');
 configFailed=false;button(document,'重新读取并发').click();
 await waitUntil(()=>growthInput()?.value==='16'&&!growthInput().disabled,'growth-read-restored');
 change(growthInput(),'24');
 configFailed=true;button(document,'重新读取并发').click();
 await waitUntil(()=>contains('读取成长并发设置失败')&&button(document,'保存成长并发').disabled,'growth-refresh-failed');
 if(growthInput().value!=='24')throw Error('growth-failed-read-erased-draft');
 button(document,'保存成长并发').click();await delay(100);
 if(configWrites!==1)throw Error('growth-stale-snapshot-write');
 configFailed=false;button(document,'重新读取并发').click();
 await waitUntil(()=>growthInput()?.value==='16'&&!growthInput().disabled,'growth-second-read-restored');
 change(growthInput(),'24');unknownGrowth=true;
 await waitUntil(()=>!button(document,'保存成长并发').disabled,'growth-change-ready');button(document,'保存成长并发').click();
 await waitUntil(()=>configWrites===2&&contains('草稿已保留，请重新读取核对')&&button(document,'保存成长并发').disabled,'growth-unknown-fenced');
 if(growthInput().value!=='24')throw Error('growth-unknown-erased-draft');
 button(document,'保存成长并发').click();await delay(100);
 if(configWrites!==2)throw Error('growth-unknown-replayed');
 unknownGrowth=false;button(document,'重新读取并发').click();
 await waitUntil(()=>growthInput()?.value==='24'&&!growthInput().disabled,'growth-unknown-readback');
 change(growthInput(),'32');await waitUntil(()=>!button(document,'保存成长并发').disabled,'growth-final-change');
 button(document,'保存成长并发').click();
 await waitUntil(()=>configWrites===3&&contains('当前配置 32')&&button(document,'保存成长并发').disabled,'growth-confirmed-save');
 if(blocked||configWrites!==3)throw Error('config-write-replayed');
 await report('ok-growth-config-read-failure-unknown-and-recovery');
 location.hash='#/reqproxy';
 const rulesTab=()=>[...document.querySelectorAll('[role="tab"]')].find(el=>el.innerText.includes('筛选规则'));
 await waitUntil(()=>rulesTab()&&contains('WorkBuddy 2')&&contains('Raccoon 1'),'proxy-account-counts');
 rulesTab().click();
 const toggle=()=>document.getElementById('separate_provider_counts');
 await waitUntil(()=>toggle()&&toggle().getAttribute('aria-checked')==='false','proxy-default-shared');
 toggle().click();
 await waitUntil(()=>toggle().getAttribute('aria-checked')==='true','proxy-toggle');
 button(document,'预览模拟结果').click();
 await waitUntil(()=>contains('Raccoon cn 区约 1 账号/节点'),'proxy-provider-preview');
 if(proxyWrites||proxyRules.separate_provider_counts)throw Error('proxy-preview-saved');
 const beforeSave=proxyReads;
 button(document,'应用规则').click();
 await waitUntil(()=>proxyWrites===1&&proxyReads>beforeSave,'proxy-provider-save');
 if(!proxyRules.separate_provider_counts||proxyRules.accounts_per_node!==3||proxyRules.slot_budget_rpm!==137)throw Error('proxy-quotas-lost');
 await report('ok-provider-proxy-occupancy');
 await finish('pass-account-resources');
}
window.addEventListener('load',()=>run().catch(e=>finish('fail-'+(/^[a-z0-9-]+$/.test(e.message)?e.message:'unknown'))));
</script>`;
const shell=readFileSync('index.html','utf8').replace('<head>','<head>'+payload);
let timer, child;
const result = new Promise(resolve=>{
 const server=createServer((req,res)=>{
   const path=req.url;
   if(path==='/'){res.setHeader('Content-Type','text/html; charset=utf-8');res.end(shell);return;}
   if(/^\/assets\/index-[a-zA-Z0-9_-]+\.(js|css)$/.test(path)){res.setHeader('Content-Type',path.endsWith('js')?'text/javascript':'text/css');res.end(readFileSync('.'+path));return;}
   if(/^\/report\/[a-z0-9-]+$/.test(path)){
    let tag=path.slice(8);console.log(tag);res.end();
    if(!tag.startsWith('ok-')){resolve(tag.startsWith('pass-'));server.close();}return;
   }
   res.writeHead(404);res.end();
 });
 server.listen(0,'127.0.0.1',()=>{
  const port=server.address().port;
  child=spawn('/usr/bin/google-chrome',['--headless','--user-data-dir='+profile,'--disable-background-networking','--disable-sync','--disable-component-update','--disable-extensions','--disable-gpu','--no-default-browser-check','--no-first-run','--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1','http://127.0.0.1:'+port+'/#/requests'],{stdio:['ignore','ignore','pipe']});
  let diag='';child.stderr.on('data',c=>diag=(diag+c).slice(-3000));
  child.on('exit',code=>{if(code)console.log('Chrome status',code,/sandbox|namespace/i.test(diag)?'sandbox':'other');server.close();resolve(false);});
  timer=setTimeout(()=>{console.log('timeout');server.close();resolve(false);},40000);
 });
});
const ok=await result;
clearTimeout(timer);
if(child?.exitCode===null){let closing=once(child,'exit');child.kill('SIGTERM');await closing;}
process.exitCode=ok?0:1;
