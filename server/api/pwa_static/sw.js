// Push payload is decrypted by the browser. Do not cache message contents.
self.addEventListener('install',()=>self.skipWaiting());
self.addEventListener('activate',e=>e.waitUntil(self.clients.claim()));
self.addEventListener('push',e=>{
 let m={};
 try{if(e.data)m=e.data.json()||{};}catch{}
 const title=typeof m.title==='string'&&m.title?m.title:'RelayProxy';
 const body=typeof m.body==='string'&&m.body?m.body:'收到一条新消息，打开应用查看。';
 const options={body,icon:'/pwa/icon-192.png'};
 if(typeof m.id==='string'&&m.id)options.tag='relayproxy-'+m.id;
 e.waitUntil(self.registration.showNotification(title,options).then(()=>self.clients.matchAll({type:'window',includeUncontrolled:true})).then(cs=>cs.forEach(c=>c.postMessage('refresh'))));
});
self.addEventListener('notificationclick',e=>{e.notification.close();e.waitUntil(self.clients.matchAll({type:'window',includeUncontrolled:true}).then(cs=>{const c=cs.find(c=>new URL(c.url).pathname.startsWith('/pwa/'));return c?c.focus():self.clients.openWindow('/pwa/');}));});
