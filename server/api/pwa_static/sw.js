// Never cache authenticated responses, messages, or verification codes.
self.addEventListener('install',()=>self.skipWaiting());
self.addEventListener('activate',e=>e.waitUntil(self.clients.claim()));
self.addEventListener('push',e=>e.waitUntil(self.registration.showNotification('RelayProxy',{body:'收到一条新消息，打开应用查看。',icon:'/pwa/icon.svg',tag:'relayproxy-message'}).then(()=>self.clients.matchAll({type:'window',includeUncontrolled:true})).then(cs=>cs.forEach(c=>c.postMessage('refresh')))));
self.addEventListener('notificationclick',e=>{e.notification.close();e.waitUntil(self.clients.matchAll({type:'window',includeUncontrolled:true}).then(cs=>{const c=cs.find(c=>new URL(c.url).pathname.startsWith('/pwa/'));return c?c.focus():self.clients.openWindow('/pwa/');}));});