const test=require('node:test');
const assert=require('node:assert/strict');
const fs=require('node:fs');
const path=require('node:path');
const read=n=>fs.readFileSync(path.join(__dirname,'pwa_static',n),'utf8');
const html=read('index.html'),js=read('app.js'),css=read('style.css');
test('PWA DOM references resolve and IDs are unique',()=>{
 const ids=[...html.matchAll(/\bid="([^"]+)"/g)].map(m=>m[1]);
 assert.equal(new Set(ids).size,ids.length);
 for(const m of js.matchAll(/\$\('([^']+)'\)/g))assert.ok(ids.includes(m[1]),'missing element '+m[1]);
});
test('messages lead, settings and composer have separate surfaces',()=>{
 assert.match(html,/<main id="inbox"[\s\S]*?<\/main>/);
 const inbox=html.match(/<main id="inbox"[\s\S]*?<\/main>/)[0];
 assert.doesNotMatch(inbox,/id="send"|id="push"|id="logout"/);
 assert.match(html,/<dialog id="compose-dialog"/);
 assert.match(html,/<main id="settings"/);
 assert.match(css,/@media\(min-width:760px\)/);
 assert.match(css,/@media\(prefers-color-scheme:dark\)/);
});
test('user message data uses textContent and push subscription retains encryption keys',()=>{
 assert.match(js,/e\.textContent=text/);
 assert.match(js,/p256dh:b64\(pub\),auth:b64\(auth\)/);
 assert.match(js,/if\(document\.hidden\)return/);
 assert.match(js,/messages\/manage/);
 assert.match(js,/if\(next!==signature\|\|force\)/);
});
