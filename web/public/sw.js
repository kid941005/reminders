/* global self, clients */
// 只处理推送与点击，不拦截 fetch：缓存策略仍由浏览器/服务端决定，避免
// Service Worker 变成第二套缓存层。
self.addEventListener('install', () => {
  self.skipWaiting()
})

self.addEventListener('activate', (event) => {
  event.waitUntil(self.clients.claim())
})

self.addEventListener('push', (event) => {
  let data = {}
  if (event.data) {
    try {
      data = event.data.json()
    } catch {
      data = { body: event.data.text() }
    }
  }
  const title = data.title || '提醒事项'
  const options = {
    body: data.body || '',
    icon: new URL('favicon-192.png', self.registration.scope).href,
    badge: new URL('favicon-32.png', self.registration.scope).href,
    tag: data.tag || undefined,
    renotify: Boolean(data.tag),
    data: { url: data.url || '/' },
  }
  event.waitUntil(self.registration.showNotification(title, options))
})

self.addEventListener('notificationclick', (event) => {
  event.notification.close()
  const target = new URL(event.notification.data?.url || '/', self.registration.scope).href
  event.waitUntil((async () => {
    const windows = await self.clients.matchAll({ type: 'window', includeUncontrolled: true })
    for (const client of windows) {
      if (client.url === target && 'focus' in client) return client.focus()
    }
    const existing = windows.find((client) => 'focus' in client)
    if (existing) return existing.focus()
    if (self.clients.openWindow) return self.clients.openWindow(target)
  })())
})
