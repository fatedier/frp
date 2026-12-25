import {
  createRouter,
  createWebHashHistory,
  type RouteLocationNormalized,
} from 'vue-router'
import { ElMessage } from 'element-plus'
import ClientConfigure from '../views/ClientConfigure.vue'
import ProxyDetail from '../views/ProxyDetail.vue'
import ProxyEdit from '../views/ProxyEdit.vue'
import ProxyList from '../views/ProxyList.vue'
import VisitorDetail from '../views/VisitorDetail.vue'
import VisitorEdit from '../views/VisitorEdit.vue'
import VisitorList from '../views/VisitorList.vue'
import { useProxyStore } from '../stores/proxy'
import { useVisitorStore } from '../stores/visitor'
import type { StoreScope } from '../stores/store-availability'

const router = createRouter({
  history: createWebHashHistory(),
  routes: [
    {
      path: '/',
      redirect: '/proxies',
    },
    {
      path: '/proxies',
      name: 'ProxyList',
      component: ProxyList,
    },
    {
      path: '/proxies/detail/:name',
      name: 'ProxyDetail',
      component: ProxyDetail,
    },
    {
      path: '/proxies/create',
      name: 'ProxyCreate',
      component: ProxyEdit,
      meta: { requiresStore: 'proxy' satisfies StoreScope },
    },
    {
      path: '/proxies/:name/edit',
      name: 'ProxyEdit',
      component: ProxyEdit,
      meta: { requiresStore: 'proxy' satisfies StoreScope },
    },
    {
      path: '/visitors',
      name: 'VisitorList',
      component: VisitorList,
    },
    {
      path: '/visitors/detail/:name',
      name: 'VisitorDetail',
      component: VisitorDetail,
    },
    {
      path: '/visitors/create',
      name: 'VisitorCreate',
      component: VisitorEdit,
      meta: { requiresStore: 'visitor' satisfies StoreScope },
    },
    {
      path: '/visitors/:name/edit',
      name: 'VisitorEdit',
      component: VisitorEdit,
      meta: { requiresStore: 'visitor' satisfies StoreScope },
    },
    {
      path: '/config',
      name: 'ClientConfigure',
      component: ClientConfigure,
    },
  ],
})

export async function guardStoreRoute(to: RouteLocationNormalized) {
  const storeRecord = to.matched.find((record) =>
    Boolean(record.meta.requiresStore),
  )
  if (!storeRecord) {
    return true
  }

  const scope: StoreScope =
    storeRecord.meta.requiresStore === 'visitor' ||
    to.path.startsWith('/visitors')
      ? 'visitor'
      : 'proxy'
  const fallbackRoute =
    scope === 'visitor' ? { name: 'VisitorList' } : { name: 'ProxyList' }

  try {
    const enabled =
      scope === 'visitor'
        ? await useVisitorStore().checkStoreEnabled()
        : await useProxyStore().checkStoreEnabled()
    if (enabled) {
      return true
    }

    ElMessage.warning(
      'Store is disabled. Enable Store in frpc config to create or edit store entries.',
    )
    return fallbackRoute
  } catch (err: any) {
    ElMessage.error(
      'Failed to check store status: ' + (err?.message || 'Unknown error'),
    )
    return fallbackRoute
  }
}

router.beforeEach(guardStoreRoute)

export default router
