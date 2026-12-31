import { ref } from 'vue'
import { resolveRemoteTarget } from '../utils/remotepath'

const PROBE_TIMEOUT_MS = 15000

/**
 * Encapsulates SFTP connection lifecycle, sticky-intent probing, self-healing reconnect,
 * and shared memory-target fallback logic between connect() and syncConnection().
 */
export function useSftpConnection({
  host,
  connected = ref(false),
  pendingPath = ref(''),
  pendingHome = ref(false),
  remotePath,
  remoteItems,
  remoteSelection,
  remoteLoading,
  transfers,
  sftpui,
  locations,
  sel,
  abortPendingForHost,
  fetchRemote,
  loadRemote,
  bumpRemoteSeq,
  err,
  warn,
  info,
  bindings,
  probeTimeoutMs = PROBE_TIMEOUT_MS,
}) {
  const { SftpConnect, SftpDisconnect, SftpConnected, SftpHome, SftpProbe } = bindings

  let probing = false
  let recovering = false
  let connEpoch = 0

  function bumpEpoch() {
    connEpoch++
    return connEpoch
  }

  function isStale(h, epoch) {
    return host.value !== h || epoch !== connEpoch
  }

  async function probeTimed(h) {
    const started = performance.now()
    let timer = null
    let state = 'unknown'
    try {
      state = await Promise.race([
        Promise.resolve(SftpProbe(h)).then((ok) => (ok ? 'ok' : 'lost')),
        new Promise((resolve) => { timer = setTimeout(() => resolve('unknown'), probeTimeoutMs) }),
      ])
    } catch {
      state = 'unknown'
    } finally {
      if (timer !== null) clearTimeout(timer)
    }
    await info('探活耗时 ' + Math.round(performance.now() - started) + 'ms')
    return state
  }

  async function recoverConnection(h) {
    if (recovering || !h) return
    recovering = true
    const epoch = connEpoch
    try {
      if (isStale(h, epoch)) return
      await warn('远端连接已失效（主机休眠或网络中断），正在重连…')
      if (isStale(h, epoch)) return
      try { await SftpDisconnect(h) } catch { /* 清理失败不中断自愈 */ }
      if (isStale(h, epoch)) return
      connected.value = false
      remoteItems.value = []
      sel.clear(remoteSelection)
      pendingPath.value = ''
      pendingHome.value = false
      if (isStale(h, epoch)) return
      await connect()
      if (isStale(h, epoch)) return
      if (connected.value) await info('已重新连接 ' + h)
      else await err('重连失败：连接未建立，请手动点「连接」')
    } finally {
      recovering = false
    }
  }

  async function verifyRemote(h = host.value) {
    if (!h || host.value !== h || !connected.value || probing) return
    probing = true
    try {
      const state = await probeTimed(h)
      if (host.value !== h) return
      if (state === 'lost' && connected.value) await recoverConnection(h)
    } finally {
      probing = false
    }
  }

  async function remoteOpFailed(e, h = host.value) {
    try {
      await err(e)
    } catch {
      // 日志系统自身故障也不能因此跳过链路复核
    }
    try {
      await verifyRemote(h)
    } catch (e2) {
      try { await err(e2) } catch { /* 绝不外泄 rejection */ }
    }
  }

  // Shared landing/fallback logic used by both connect() and syncConnection().
  // Returns true if landing succeeded and loadRemote() should run, false on abort/fallback failure.
  async function landOnRemote(h, epoch, { commitHomeBeforeFallback = false } = {}) {
    let home = '/'
    try { home = await SftpHome(h) } catch { home = '/' }
    if (isStale(h, epoch)) return false
    const target = resolveRemoteTarget({
      pendingPath: pendingPath.value,
      pendingHome: pendingHome.value,
      remembered: sftpui.lastPathFor('remote', h),
      home,
    })
    pendingPath.value = ''
    pendingHome.value = false
    connected.value = true
    remotePath.value = target.path
    if (target.fromMemory && target.path !== home) {
      try {
        await fetchRemote(target.path, h)
      } catch {
        if (isStale(h, epoch)) return false
        if (commitHomeBeforeFallback) {
          remotePath.value = home
          await fetchRemote(home, h)
        } else {
          try {
            await fetchRemote(home, h)
          } catch (e2) {
            err(e2)
            if (!isStale(h, epoch)) connected.value = false
            return false
          }
          if (isStale(h, epoch)) return false
          remotePath.value = home
        }
        if (isStale(h, epoch)) return false
        warn('上次的远程目录 ' + target.path + ' 已不可用，已回到 ' + home)
      }
    }
    return !isStale(h, epoch)
  }

  function onHostChange() {
    bumpRemoteSeq()
    connEpoch++
    connected.value = false
    remoteLoading.value = false
    remoteItems.value = []
    sel.clear(remoteSelection)
    pendingPath.value = ''
    pendingHome.value = false
    abortPendingForHost(transfers.value, host.value)
  }

  async function connect() {
    const h = host.value
    if (!h) return
    const epoch = connEpoch
    if (!sftpui.loaded) await sftpui.load().catch(err)
    if (isStale(h, epoch)) return
    try {
      await SftpConnect(h)
      if (isStale(h, epoch)) return
      const ok = await landOnRemote(h, epoch, { commitHomeBeforeFallback: true })
      if (!ok) return
      await loadRemote()
      if (isStale(h, epoch)) return
      try { await locations.addRemoteRecent(h, remotePath.value) } catch (e) { err(e) }
    } catch (e) {
      err(e)
      if (!isStale(h, epoch)) {
        pendingPath.value = ''
        pendingHome.value = false
        connected.value = false
      }
    }
  }

  async function disconnect() {
    const h = host.value
    bumpRemoteSeq()
    connEpoch++
    connected.value = false
    remoteLoading.value = false
    remoteItems.value = []
    sel.clear(remoteSelection)
    pendingPath.value = ''
    pendingHome.value = false
    if (!h) return
    try { await SftpDisconnect(h) } catch (e) { err(e) }
  }

  async function syncConnection() {
    const h = host.value
    if (!h) return
    const epoch = connEpoch
    if (connected.value) {
      if (probing) return
      probing = true
      try {
        const state = await probeTimed(h)
        if (isStale(h, epoch)) return
        if (state === 'lost') await recoverConnection(h)
      } catch { /* 探针本身失败不改变现状 */ }
      finally { probing = false }
      return
    }
    try {
      const ok = await SftpConnected(h)
      if (isStale(h, epoch) || connected.value) return
      if (!ok) { connected.value = false; return }
      const landed = await landOnRemote(h, epoch, { commitHomeBeforeFallback: false })
      if (!landed) return
      await loadRemote()
    } catch { /* 状态查询失败时保持现状 */ }
  }

  return {
    connected,
    pendingPath,
    pendingHome,
    bumpEpoch,
    probeTimed,
    verifyRemote,
    remoteOpFailed,
    recoverConnection,
    onHostChange,
    connect,
    disconnect,
    syncConnection,
    isProbing: () => probing,
    isRecovering: () => recovering,
    currentEpoch: () => connEpoch,
  }
}
