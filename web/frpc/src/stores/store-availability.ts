import { defineStore } from 'pinia'
import { ref } from 'vue'

export type StoreScope = 'proxy' | 'visitor'

export function isHttpNotFound(err: unknown): boolean {
  return (err as { status?: number } | null)?.status === 404
}

export const useStoreAvailabilityStore = defineStore(
  'storeAvailability',
  () => {
    const storeEnabled = ref(false)
    const storeChecked = ref(false)

    const runStoreRequest = async <T>(
      fetcher: () => Promise<T>,
      onDisabled?: () => void,
    ): Promise<T | null> => {
      try {
        const result = await fetcher()
        storeEnabled.value = true
        storeChecked.value = true
        return result
      } catch (err: unknown) {
        if (isHttpNotFound(err)) {
          storeEnabled.value = false
          storeChecked.value = true
          onDisabled?.()
          return null
        }
        throw err
      }
    }

    const ensureStoreEnabled = async (
      loadStore: () => Promise<void>,
    ): Promise<boolean> => {
      if (storeChecked.value) {
        return storeEnabled.value
      }
      await loadStore()
      return storeEnabled.value
    }

    return {
      storeEnabled,
      storeChecked,
      runStoreRequest,
      ensureStoreEnabled,
    }
  },
)
