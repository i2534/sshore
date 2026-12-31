import { ref } from 'vue'
import { clampLogHeight, LOG_DEFAULT_H } from '../utils/logpane'

/**
 * Vertical drag/keyboard splitter controller for resizing the bottom panel.
 * Preserves left-button-only drag, blur cleanup, Shift-key guard, and idempotent teardown.
 */
export function useVerticalSplitter(initialHeight = LOG_DEFAULT_H) {
  const logHeight = ref(initialHeight)
  let splitterStart = null

  function onSplitterUp() {
    splitterStart = null
    window.removeEventListener('mousemove', onSplitterMove)
    window.removeEventListener('mouseup', onSplitterUp)
    window.removeEventListener('blur', onSplitterUp)
  }

  function onSplitterMove(ev) {
    if (!splitterStart) return
    logHeight.value = clampLogHeight(splitterStart.h + (splitterStart.y - ev.clientY))
  }

  function onSplitterDown(ev) {
    if (ev.button !== 0) return
    splitterStart = { y: ev.clientY, h: logHeight.value }
    window.addEventListener('mousemove', onSplitterMove)
    window.addEventListener('mouseup', onSplitterUp)
    window.addEventListener('blur', onSplitterUp)
    ev.preventDefault()
  }

  function onSplitterKey(ev) {
    if (ev.shiftKey) return
    if (ev.key === 'ArrowUp') {
      logHeight.value = clampLogHeight(logHeight.value + 16)
      ev.preventDefault()
    } else if (ev.key === 'ArrowDown') {
      logHeight.value = clampLogHeight(logHeight.value - 16)
      ev.preventDefault()
    }
  }

  return {
    logHeight,
    onSplitterDown,
    onSplitterMove,
    onSplitterUp,
    onSplitterKey,
  }
}
