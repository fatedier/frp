import { defineStore, storeToRefs } from 'pinia'
import { ref } from 'vue'
import type { VisitorDefinition } from '../types'
import {
  listStoreVisitors,
  createStoreVisitor,
  updateStoreVisitor,
  deleteStoreVisitor,
} from '../api/frpc'
import { useStoreAvailabilityStore } from './store-availability'

export const useVisitorStore = defineStore('visitor', () => {
  const storeAvailability = useStoreAvailabilityStore()
  const { storeEnabled, storeChecked } = storeToRefs(storeAvailability)

  const storeVisitors = ref<VisitorDefinition[]>([])
  const loading = ref(false)
  const error = ref<string | null>(null)

  const fetchStoreVisitors = async () => {
    loading.value = true
    error.value = null
    try {
      const res = await storeAvailability.runStoreRequest(
        () => listStoreVisitors(),
        () => {
          storeVisitors.value = []
        },
      )
      if (res) {
        storeVisitors.value = res.visitors || []
      }
    } catch (err: any) {
      error.value = err?.message || 'Failed to fetch store visitors'
      throw err
    } finally {
      loading.value = false
    }
  }

  const checkStoreEnabled = async () => {
    return storeAvailability.ensureStoreEnabled(fetchStoreVisitors)
  }

  const refreshStoreVisitorsQuietly = async () => {
    try {
      await fetchStoreVisitors()
    } catch {
      // Preserve error.value without failing a committed store mutation
    }
  }

  const createVisitor = async (data: VisitorDefinition) => {
    await createStoreVisitor(data)
    await refreshStoreVisitorsQuietly()
  }

  const updateVisitor = async (name: string, data: VisitorDefinition) => {
    await updateStoreVisitor(name, data)
    await refreshStoreVisitorsQuietly()
  }

  const deleteVisitor = async (name: string) => {
    await deleteStoreVisitor(name)
    await refreshStoreVisitorsQuietly()
  }

  return {
    storeVisitors,
    storeEnabled,
    storeChecked,
    loading,
    error,
    fetchStoreVisitors,
    checkStoreEnabled,
    createVisitor,
    updateVisitor,
    deleteVisitor,
  }
})
