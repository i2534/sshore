<script setup>
import { computed } from 'vue'

const props = defineProps({
  // 后端 App.GetConfigStatus() → { read_only, error, config_path, backup_path, backup_ok }
  status: { type: Object, default: null },
})

const visible = computed(() => !!(props.status && props.status.read_only))
const backupText = computed(() => {
  const s = props.status || {}
  if (s.backup_ok) return s.backup_path ? '已备份到 ' + s.backup_path : '已备份'
  if (s.backup_path) return '备份失败（' + s.backup_path + '）'
  return '备份未成功'
})
</script>

<template>
  <!-- 持久配置只读警告：没有关闭按钮，不能像 fatal 横幅那样被用户关掉后遗忘；
       路径/错误/备份状态逐项展示，便于定位配置文件损坏原因。 -->
  <div v-if="visible" class="cfg-readonly" role="alert" data-role="config-readonly">
    <div class="cfg-main">⚠ 配置只读模式：当前无法安全写回配置文件，本次会话中的设置修改不会保存。</div>
    <div v-if="status.error" class="cfg-line cfg-err">错误：{{ status.error }}</div>
    <div v-if="status.config_path" class="cfg-line">配置文件：{{ status.config_path }}</div>
    <div class="cfg-line">备份状态：{{ backupText }}</div>
  </div>
</template>

<style scoped>
.cfg-readonly {
  background: var(--warning);
  color: var(--on-warning, #1b1b1b);
  padding: 8px 12px;
  border-radius: 6px;
  margin-bottom: 12px;
  font-size: var(--fs-13);
  line-height: 1.5;
}
.cfg-main { font-weight: 600; }
.cfg-line { margin-top: 2px; word-break: break-all; }
.cfg-err { font-weight: 600; }
</style>
