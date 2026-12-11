// 浏览器 Web Push 的前端封装：负责 Service Worker 注册、通知权限、订阅与
// 退订。真正的加密与投递都在服务端完成，这里只把 PushSubscription 交给后端。
export interface WebPushSubscriptionJSON {
  endpoint: string
  keys: { p256dh: string; auth: string }
}

export function webPushSupported(): boolean {
  return typeof window !== 'undefined'
    && 'serviceWorker' in navigator
    && 'PushManager' in window
    && 'Notification' in window
}

export function webPushSecure(): boolean {
  return typeof window !== 'undefined' && window.isSecureContext
}

let registrationPromise: Promise<ServiceWorkerRegistration> | null = null

export function registerWebPushServiceWorker(): Promise<ServiceWorkerRegistration> {
  if (!('serviceWorker' in navigator)) {
    return Promise.reject(new Error('当前浏览器不支持 Service Worker'))
  }
  if (!registrationPromise) {
    const base = import.meta.env.BASE_URL || '/'
    registrationPromise = navigator.serviceWorker
      .register(`${base}sw.js`, { scope: base })
      .then(() => navigator.serviceWorker.ready)
      .catch((error) => {
        registrationPromise = null
        throw error
      })
  }
  return registrationPromise
}

// urlBase64ToUint8Array 把 VAPID 公钥从 URL-safe Base64 还原为 Uint8Array，
// 这是 PushManager.subscribe 唯一接受的格式。
function urlBase64ToUint8Array(base64: string): Uint8Array<ArrayBuffer> {
  const padded = (base64 + '='.repeat((4 - (base64.length % 4)) % 4)).replace(/-/g, '+').replace(/_/g, '/')
  const raw = window.atob(padded)
  const output = new Uint8Array(new ArrayBuffer(raw.length))
  for (let i = 0; i < raw.length; i += 1) output[i] = raw.charCodeAt(i)
  return output
}

export async function enableWebPush(publicKey: string): Promise<WebPushSubscriptionJSON> {
  if (!webPushSupported()) throw new Error('当前浏览器不支持 Web Push')
  if (!webPushSecure()) throw new Error('浏览器推送需要 HTTPS 或 localhost 环境')
  if (!publicKey) throw new Error('服务端尚未生成推送密钥')

  const permission = await Notification.requestPermission()
  if (permission !== 'granted') {
    throw new Error(permission === 'denied'
      ? '浏览器已拒绝通知权限，请在站点设置中重新允许后重试'
      : '未获得通知权限，无法启用浏览器推送')
  }

  const registration = await registerWebPushServiceWorker()
  const existing = await registration.pushManager.getSubscription()
  if (existing) {
    const json = existing.toJSON() as WebPushSubscriptionJSON
    if (json.endpoint && json.keys?.p256dh && json.keys?.auth) return json
    await existing.unsubscribe()
  }
  const subscription = await registration.pushManager.subscribe({
    userVisibleOnly: true,
    applicationServerKey: urlBase64ToUint8Array(publicKey),
  })
  const json = subscription.toJSON() as WebPushSubscriptionJSON
  if (!json.endpoint || !json.keys?.p256dh || !json.keys?.auth) {
    throw new Error('浏览器没有返回有效的推送订阅')
  }
  return json
}
