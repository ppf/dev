'use strict';
// For a device without declarative Web Push: shows the notification dev serve sent and opens its link on a tap.
// It answers no request of the page and keeps nothing.
self.addEventListener('push', e => {
  let n = {};
  try { n = e.data.json().notification || {}; } catch {} // shown all the same: a push without a notification costs the permission
  e.waitUntil(self.registration.showNotification(n.title || 'dev', { body: n.body || '', data: n.navigate || '/manager' }));
});
self.addEventListener('notificationclick', e => {
  e.notification.close();
  e.waitUntil(self.clients.openWindow(e.notification.data));
});
