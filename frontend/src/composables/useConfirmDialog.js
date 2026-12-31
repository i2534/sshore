import { ref } from 'vue'

/**
 * Promise-based confirm/prompt dialog controller paired with AppDialog.vue.
 * Canceling any previously pending promise prevents dangling resolvers when
 * a new dialog opens before the previous one settles.
 */
export function useConfirmDialog() {
  const dialog = ref({ visible: false, mode: 'confirm', title: '', message: '', placeholder: '', initial: '' })
  let dialogResolve = null

  function settle(value) {
    dialog.value.visible = false
    if (dialogResolve) {
      const resolve = dialogResolve
      dialogResolve = null
      resolve(value)
    }
  }

  function open(mode, title, message, initial = '', placeholder = '') {
    if (dialogResolve) {
      const prev = dialogResolve
      dialogResolve = null
      prev(null)
    }
    return new Promise((resolve) => {
      dialog.value = { visible: true, mode, title, message, placeholder, initial }
      dialogResolve = resolve
    })
  }

  function openConfirm(title, message) {
    return open('confirm', title, message)
  }

  function openPrompt(title, message, initial = '', placeholder = '') {
    return open('prompt', title, message, initial, placeholder)
  }

  function onDialogOk(value = true) {
    // confirm 模式下只关心用户确认，防呆避免空串等 falsy 载荷静默中止操作
    settle(dialog.value.mode === 'prompt' ? value : true)
  }

  function onDialogCancel() {
    settle(null)
  }

  return { dialog, openConfirm, openPrompt, onDialogOk, onDialogCancel }
}
