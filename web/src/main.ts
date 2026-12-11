import { createApp } from 'vue'
import { createPinia } from 'pinia'
import router from './router'
import App from './App.vue'
import './style.css'
import { dismissBootSplash } from './utils/boot'
import { initLiquidGlass } from './utils/liquidGlass'
import { registerWebPushServiceWorker, webPushSupported } from './services/webpush'

const app = createApp(App)
app.use(createPinia())
app.use(router)
app.mount('#app')

// 首个路由（含全局守卫里的启动引导请求）落定后才收起首屏骨架：在那之前
// router-view 还是空的，过早移除等于把白屏还回去。
void router.isReady().then(() => {
  dismissBootSplash()
  // 等首个路由渲染完成后再生成 SDF 折射贴图，避免对隐藏/零尺寸面板做无效计算。
  initLiquidGlass()
  // 提前注册 Service Worker，用户点「启用推送」时订阅可以立即完成；不支持
  // 的环境（例如非 HTTPS 的局域网地址）静默跳过，不影响其它功能。
  if (webPushSupported()) void registerWebPushServiceWorker().catch(() => undefined)
})
