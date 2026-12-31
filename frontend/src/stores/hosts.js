import { defineStore } from 'pinia'
import { ListHosts } from '../../wailsjs/go/main/App'

export const useHostsStore = defineStore('hosts', {
  state: () => ({
    hosts: [],
    loading: false,
    loaded: false,
    error: '',
  }),
  actions: {
    async load(force = false) {
      if (this.loaded && !force && this.hosts.length > 0) {
        return this.hosts
      }
      if (this.loading) {
        return this.hosts
      }
      this.loading = true
      try {
        this.hosts = (await ListHosts()) || []
        this.loaded = true
        this.error = ''
      } catch (e) {
        this.error = String(e)
        throw e
      } finally {
        this.loading = false
      }
      return this.hosts
    },
  },
})
