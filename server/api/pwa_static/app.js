'use strict';
const $=id=>document.getElementById(id), base='/api/v1/pwa/';
const status=t=>$('status').textContent=t, notice=t=>$('notice').textContent=t;
let profile=null, ready=false, timer=null, pending=false;
const b64=buf=>btoa(String.fromCharCode(...new Uint8Array(buf))).replace(/\+/g,'-').replace(/\//g,'_').replace(/=+$/,'');
const unb64=s=>Uint8Array.from(atob(s.replace(/-/g,'+').replace(/_/g,'/')+'='.repeat((4-s.length%4)%4)),c=>c.charCodeAt(0));
async function api(path,method='GET',body){
 const r=await fetch(base+path,{method,credentials:'same-origin',cache:'no-store',headers:body?{'Content-Type':'application/json'}:{},body:body?JSON.stringify(body):undefined});
 if(!r.ok){const e=new Error('请求失败 ('+r.status+')');e.status=r.status;throw e;}
 return r.status===204?null:r.json();
}
function storage(){return new Promise((resolve,reject)=>{const r=indexedDB.open('relayproxy-pwa',1);r.onupgradeneeded=()=>r.result.createObjectStore('profile');r.onsuccess=()=>resolve(r.result);r.onerror=()=>reject(r.error);});}
async function stored(value,remove=false){const db=await storage();return new Promise((resolve,reject)=>{const tx=db.transaction('profile',value||remove?'readwrite':'readonly'),store=tx.objectStore('profile');const r=remove?store.delete('device'):value?store.put(value,'device'):store.get('device');tx.oncomplete=()=>{db.close();resolve(r.result)};tx.onerror=()=>{db.close();reject(tx.error)};});}
async function createProfile(identity,name){
 const keys=await crypto.subtle.generateKey({name:'ECDSA',namedCurve:'P-256'},false,['sign','verify']);
 return {identity,name,installation:crypto.randomUUID(),publicKey:b64(await crypto.subtle.exportKey('spki',keys.publicKey)),privateKey:keys.privateKey};
}
async function login(){
 if(!profile||pending)return;pending=true;
 try{
  const {nonce}=await api('challenge','POST',{});
  const {identity,name,installation,publicKey,privateKey}=profile;
  const data=new TextEncoder().encode(['relayproxy.pwa.v1',nonce,identity,name,installation,publicKey].join('\n'));
  const signature=b64(await crypto.subtle.sign({name:'ECDSA',hash:'SHA-256'},privateKey,data));
  const result=await api('session','POST',{identity,name,installation,publicKey,nonce,signature});
  ready=result.state==='approved';
  $('enroll').hidden=ready;$('inbox').hidden=!ready;
  status(ready?'已连接':result.state==='pending'?'待审批':'未授权');
  if(ready){notice('');syncPush().catch(()=>notice('通知设置同步失败，请重新开启通知。'));await refresh();await loadDevices();}
  else notice('请在 Server 管理后台检查设备审批状态。');
 }catch(e){ready=false;$('enroll').hidden=false;$('inbox').hidden=true;status('未连接');notice(e.message);}
 finally{pending=false;}
}
function card(m){
 const el=document.createElement('article'),h=document.createElement('h3'),meta=document.createElement('small'),p=document.createElement('p');
 h.textContent=(m.read?'':'● ')+m.title;meta.textContent=[m.source,new Date(m.createdAt).toLocaleString()].filter(Boolean).join(' · ');p.textContent=m.content;el.append(h,meta,p);
 if(m.verificationCode){const b=document.createElement('button');b.textContent='复制验证码 '+m.verificationCode;b.onclick=async()=>{try{await navigator.clipboard.writeText(m.verificationCode);notice('已复制验证码');}catch{notice('复制失败，请手动复制');}};el.append(b);}
 if(!m.read){const b=document.createElement('button');b.textContent='标为已读';b.onclick=async()=>{try{await api('messages/read','POST',{id:m.id});await refresh();}catch(e){notice(e.message);}};el.append(b);}
 return el;
}
async function refresh(){
 if(!ready)return;
 try{const data=await api('messages');const box=$('messages');const unread=data.filter(m=>!m.read).length;$('inbox-title').textContent=unread?'消息 · '+unread+' 未读':'消息';box.replaceChildren(...data.map(card));if(!data.length)box.textContent='暂无消息';}
 catch(e){if(e.status===401||e.status===403){ready=false;$('messages').replaceChildren();$('inbox').hidden=true;$('enroll').hidden=false;status('未连接');}notice(e.message);}
}
async function loadDevices(){const ds=await api('devices');const old=$('target').value;$('target').replaceChildren(...ds.map(d=>{const o=document.createElement('option');o.value=d.id;o.textContent=d.name;return o;}));if(ds.some(d=>d.id===old))$('target').value=old;}
$('enroll-form').onsubmit=async e=>{e.preventDefault();try{const identity=$('identity').value.trim().toLowerCase(),name=$('name').value.trim();if(profile&&profile.identity!==identity){notice('请先退出原设备，再切换身份。');return;}if(!profile)profile=await createProfile(identity,name);else profile.name=name;await stored(profile);await login();}catch(e){notice(e.message);}};
$('refresh').onclick=()=>refresh();
$('clear').onclick=async()=>{if(!confirm('清除当前设备的全部历史消息？不会影响其他设备。'))return;try{await api('messages','DELETE');await refresh();notice('已清除');}catch(e){notice(e.message);}};
$('send').onsubmit=async e=>{e.preventDefault();const b=e.submitter;b.disabled=true;try{const result=await api('messages','POST',{deviceID:$('target').value,title:$('title').value,content:$('content').value});$('content').value='';notice('已保存 · '+result.status);await refresh();}catch(e){notice(e.message);}finally{b.disabled=false;}};
async function saveSubscription(sub){const pub=sub.getKey('p256dh'),auth=sub.getKey('auth');if(!pub||!auth)throw Error('浏览器未提供推送加密密钥');await api('push/subscription','POST',{endpoint:sub.endpoint,p256dh:b64(pub),auth:b64(auth),preview:$('push-preview').checked});}
async function syncPush(){if(!('serviceWorker'in navigator)||!('PushManager'in window)||!('Notification'in window)||Notification.permission!=='granted')return;const reg=await navigator.serviceWorker.getRegistration('/pwa/');const sub=await reg?.pushManager.getSubscription();if(sub){await saveSubscription(sub);$('push').textContent='通知已开启';}}
$('push-preview').onchange=async()=>{try{localStorage.setItem('relay-pwa-preview',$('push-preview').checked?'1':'0');await syncPush();notice($('push-preview').checked?'通知将显示正文':'通知将隐藏正文');}catch(e){notice(e.message);}};
$('push').onclick=async()=>{try{if(!('serviceWorker' in navigator)||!('PushManager' in window)||!('Notification' in window))throw Error('当前浏览器不支持通知；iOS 请先添加到主屏幕。');if(await Notification.requestPermission()!=='granted')throw Error('通知权限未授予');const reg=await navigator.serviceWorker.ready;const {publicKey}=await api('push/key');let sub=await reg.pushManager.getSubscription();if(!sub)sub=await reg.pushManager.subscribe({userVisibleOnly:true,applicationServerKey:unb64(publicKey)});await saveSubscription(sub);notice('已开启通知');$('push').textContent='通知已开启';}catch(e){notice(e.message);}};
$('push-off').onclick=async()=>{try{await api('push/subscription','DELETE');if('serviceWorker'in navigator){const reg=await navigator.serviceWorker.getRegistration('/pwa/');const sub=await reg?.pushManager.getSubscription();if(sub)await sub.unsubscribe();}$('push').textContent='开启通知';notice('已关闭通知');}catch(e){notice(e.message);}};
$('logout').onclick=async()=>{try{await api('logout','POST',{});if('serviceWorker'in navigator){const reg=await navigator.serviceWorker.getRegistration('/pwa/');const sub=await reg?.pushManager.getSubscription();if(sub)await sub.unsubscribe();}await stored(null,true);profile=null;ready=false;$('messages').replaceChildren();$('inbox').hidden=true;$('enroll').hidden=false;status('未连接');notice('已退出');}catch(e){notice(e.message);}};
function schedule(){clearTimeout(timer);if(document.hidden)return;timer=setTimeout(async()=>{if(ready)await refresh();else if(profile)await login();schedule();},ready?5000:15000);}
document.addEventListener('visibilitychange',()=>{if(!document.hidden){if(ready)refresh();else if(profile)login();}schedule();});
(async()=>{try{$('push-preview').checked=localStorage.getItem('relay-pwa-preview')!=='0';if(!window.isSecureContext)throw Error('必须使用可信 HTTPS');if('serviceWorker'in navigator){navigator.serviceWorker.register('/pwa/sw.js',{scope:'/pwa/'}).catch(()=>notice('通知组件暂不可用'));navigator.serviceWorker.addEventListener('message',()=>refresh());}profile=await stored();if(profile){$('identity').value=profile.identity;$('name').value=profile.name;await login();}else status('未连接');schedule();}catch(e){notice(e.message);status('未连接');}})();