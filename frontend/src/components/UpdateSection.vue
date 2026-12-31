<script>
// 更新源是自由文本：放进「变更即保存」的 watch 会逐键 SetSettings（Normalize + saveConfig +
// Reconfigure），且并发 save 无序号，晚完成的中间态（如 "htt"）可能覆盖最终值。因此给它**单独**
// 的 ~500ms 防抖；失焦/回车（change）立即 flush，保证「敲完就走」不丢。工厂作为具名导出，
// 便于在无 jsdom/@vue/test-utils 的环境直接单测「连续输入只落盘一次」（fix round 1 A）。
export function createSourceCommitter(save, delay = 500) {
  let timer = null;
  const run = () => {
    timer = null;
    return Promise.resolve().then(save);
  };
  const commit = () => {
    if (timer !== null) clearTimeout(timer);
    timer = setTimeout(run, delay);
  };
  commit.flush = () => {
    if (timer !== null) {
      clearTimeout(timer);
      timer = null;
    }
    return run();
  };
  commit.pending = () => timer !== null;
  commit.cancel = () => {
    if (timer !== null) { clearTimeout(timer); timer = null; }
  };
  return commit;
}
</script>

<script setup>
import { computed, onMounted, onUnmounted, ref } from "vue";
import { useUpdateStore } from "../stores/update";
import { useSettingsStore } from "../stores/settings";
import { stateLabel, statusMessage, actions, progressPercent, progressText } from "../utils/update";
import { renderMarkdown } from "../utils/markdown";
import AppDialog from "./AppDialog.vue";

const update = useUpdateStore();
const settings = useSettingsStore();

// 元素与按钮矩阵全部由 utils/update.js 的纯函数决定，模板只做绑定（spec §12.1）。
const acts = computed(() => actions(update.info));
const label = computed(() => stateLabel(update.info));
const message = computed(() => statusMessage(update.info));
// 进度文案用 progressText：「已下载 / 总长」或「已下载 X」；未知总长时 progressPercent 为 null → indeterminate。
const percent = computed(() => progressPercent(update.info));
const progressLabel = computed(() => progressText(update.info));
const customSource = computed(() => Boolean(settings.updateSource));

// —— 更新源：单独 500ms 防抖，失焦/回车立即 flush（fix round 1 A） ——
// 它不在 SettingsDialog 的「变更即保存」watch 里；其它离散控件仍走原 watch，不加延迟。
const commitError = ref("");
const commitSource = createSourceCommitter(async () => {
  commitError.value = "";
  try {
    settings.apply();
    await settings.save();
  } catch (e) {
    commitError.value = e && e.message ? String(e.message) : String(e);
  }
});
// 「恢复默认」语义不变（4 字段复位），但源字段已不在 watch 列表，需显式落盘一次。
async function resetSource() {
  settings.resetUpdateSettings();
  await commitSource.flush();
}

// —— 更新说明：折叠展示 published_at + notes（spec §12.1） ——
// 用 UTC 显式格式化，避免测试/CI 因本地时区不同而漂移。
function formatPublishedAt(value) {
  if (!value) return "";
  const d = new Date(value);
  if (Number.isNaN(d.getTime())) return "";
  const p = (n) => String(n).padStart(2, "0");
  return `${d.getUTCFullYear()}-${p(d.getUTCMonth() + 1)}-${p(d.getUTCDate())} ${p(d.getUTCHours())}:${p(d.getUTCMinutes())} UTC`;
}
const publishedAt = computed(() => formatPublishedAt(update.info.published_at));

// —— https 提示：仅对「非 https 且非 loopback」的自定义源提示（spec §10.2/§12.1） ——
// http:// 仅允许 127.0.0.1 / localhost / ::1（端口不影响）；精确匹配 host，
// 避免把 loopback 假源误报为「非本机地址必须使用 https」（fix round 1 C）。
const LOOPBACK_HOSTS = new Set(["127.0.0.1", "localhost", "::1", "[::1]"]);
function isLoopbackHost(host) {
  return LOOPBACK_HOSTS.has(String(host || "").toLowerCase());
}
function needsHttpsHint(source) {
  const s = String(source || "").trim();
  if (!s) return false;
  if (s.toLowerCase().startsWith("https://")) return false;
  try {
    const u = new URL(s);
    if (u.protocol !== "http:") return true;
    return !isLoopbackHost(u.hostname);
  } catch (e) {
    return true; // 无法解析的自定义源（缺协议等）一律提示
  }
}
const httpsHint = computed(() => needsHttpsHint(settings.updateSource));
function hasInvalidProxyScheme(proxy) {
  const s = String(proxy || "").trim();
  if (!s || !s.includes("://")) return false;
  const low = s.toLowerCase();
  return !(
    low.startsWith("http://") ||
    low.startsWith("https://") ||
    low.startsWith("socks5://") ||
    low.startsWith("socks5h://")
  );
}
const proxyHint = computed(() => hasInvalidProxyScheme(settings.updateProxy));

// 更新说明与升级日志可能上千行：统一截断到 2000 字符（spec §12.1）。
const EXCERPT_LIMIT = 2000;
function excerpt(text) {
  const s = text || "";
  return s.length > EXCERPT_LIMIT ? s.slice(0, EXCERPT_LIMIT) + "…" : s;
}
const notesExcerpt = computed(() => excerpt(update.info.notes));
const notesHtml = computed(() => renderMarkdown(notesExcerpt.value));
const logExcerpt = computed(() => excerpt(update.info.pending_log));

// 失败详情：动作失败落 store.error，或后端快照带 error / pending_log / 人工升级提示。
// rawError 保留原始值供按钮矩阵判定；errorText 只用于展示 —— 状态文案已经把同一个错误讲清楚
// 时（rate-limited 的「更新源限流」、check-failed 的「检查失败：X」都整段包含它）不再重复
// 渲染一行「错误：X」，那只是视觉噪声；真正额外的细节（如 io-failed 的 "disk full"）照常显示。
const rawError = computed(() => update.error || update.info.error || "");
const errorText = computed(() => {
  const raw = rawError.value;
  if (!raw) return "";
  return message.value.includes(raw) ? "" : raw;
});
const failure = computed(() => Boolean(rawError.value || update.info.pending_log || update.info.hint === "manual-upgrade"));
// 失败时始终给「打开发布页」（可选动作矩阵之外的人工出路）。
const showOpenPage = computed(() => acts.value.openPage || failure.value);

onMounted(() => {
  // hydrate 只把失败落进 error 字段、不 rethrow（Task 14 评审 M2）；仍显式兜底，
  // 保证任何异常都不会变成未处理的 rejection。
  update.hydrate().catch(() => {});
});

// 动作失败已由 store 落进 error 字段并在失败详情区展示，这里不再向上抛（避免未处理 rejection）。
async function run(fn) {
  try {
    await fn();
  } catch (e) {
    /* 详情见 store.error */
  }
}

// 跳过/取消跳过后必须重读设置：后端直接改了 TOML，前端快照会过期（spec §6 第 2 条）。
async function skip() {
  await run(() => update.skip(update.info.latest));
  try { await settings.load(); } catch (e) { commitError.value = e && e.message ? String(e.message) : String(e); }
}
async function clearSkip() {
  await run(() => update.clearSkip());
  try { await settings.load(); } catch (e) { commitError.value = e && e.message ? String(e.message) : String(e); }
}
onUnmounted(() => { if (commitSource.cancel) commitSource.cancel(); });
const confirmApplyOpen = ref(false);
async function applyNow() {
  if (customSource.value) {
    confirmApplyOpen.value = true;
    return;
  }
  await run(() => update.apply());
}
async function confirmApply() {
  confirmApplyOpen.value = false;
  await run(() => update.apply());
}
</script>

<template>
  <section class="group update">
    <h3>更新</h3>
    <div class="update-card">
      <p class="meta">{{ label }}</p>
      <p class="status">{{ message }}</p>

      <p v-if="errorText" class="warn">错误：{{ errorText }}</p>
      <p v-if="update.info.pending_log" class="warn">上次升级未完成，日志：{{ logExcerpt }}</p>
      <p v-if="update.info.hint === 'manual-upgrade'" class="warn">
        安装目录不可写，请按手动步骤升级（可打开发布页手动下载）。
      </p>

      <div v-if="update.info.state === 'downloading'" class="bar" :class="{ indet: percent === null }">
        <div class="fill" :style="percent === null ? {} : { width: percent + '%' }" />
        <span class="pct">{{ progressLabel }}</span>
      </div>

      <details v-if="notesHtml || publishedAt">
        <summary>更新说明</summary>
        <p v-if="publishedAt" class="meta">发布于 {{ publishedAt }}</p>
        <div v-if="notesHtml" class="notes-md" v-html="notesHtml" />
      </details>

      <div class="btns">
        <button v-if="acts.check" :disabled="update.info.state === 'checking'" @click="run(() => update.check())">立即检查更新</button>
        <button v-if="acts.download" class="primary" @click="run(() => update.download())">下载更新</button>
        <button v-if="acts.cancel" @click="run(() => update.cancel())">取消下载</button>
        <button v-if="acts.apply" class="primary" @click="applyNow()">重启并升级</button>
        <button v-if="acts.discard" @click="run(() => update.discard())">删除已下载的更新</button>
        <button v-if="acts.skip" @click="skip()">跳过此版本</button>
        <button v-if="acts.clearSkip" @click="clearSkip()">取消跳过</button>
        <button v-if="showOpenPage" @click="run(() => update.openPage())">打开发布页</button>
      </div>
    </div>

    <div class="field">
      <label class="check"><input v-model="settings.updateCheckAuto" type="checkbox" /> 自动检查更新</label>
    </div>
    <div class="field">
      <label for="update-interval">检查间隔</label>
      <select id="update-interval" v-model.number="settings.updateCheckIntervalHours">
        <option :value="12">12 小时</option>
        <option :value="24">24 小时</option>
        <option :value="48">48 小时</option>
        <option :value="168">168 小时（7 天）</option>
        <option :value="0">关闭轮询</option>
      </select>
    </div>
    <div class="field">
      <label for="update-source">更新源</label>
      <input
        id="update-source"
        v-model="settings.updateSource"
        placeholder="默认 GitHub（可填镜像 API 地址）"
        @input="commitSource"
        @change="commitSource.flush"
        @keyup.enter="commitSource.flush"
      />
      <button class="link" @click="resetSource()">恢复默认</button>
    </div>
    <div class="field">
      <label for="update-proxy">代理地址</label>
      <input
        id="update-proxy"
        v-model="settings.updateProxy"
        placeholder="留空跟随系统代理（如 socks5://127.0.0.1:10808）"
        @input="commitSource"
        @change="commitSource.flush"
        @keyup.enter="commitSource.flush"
      />
    </div>
    <p v-if="settings.updateSkippedVersion" class="meta">已跳过版本：{{ settings.updateSkippedVersion }}（只读）</p>
    <p v-if="httpsHint" class="warn">非本机地址必须使用 https。</p>
    <p v-if="proxyHint" class="warn">代理地址仅支持 http://、https://、socks5://、socks5h:// 或 host:port。</p>
    <p v-if="commitError" class="warn">保存失败：{{ commitError }}</p>
    <AppDialog
      :visible="confirmApplyOpen"
      mode="confirm"
      title="确认升级"
      message="更新源为自定义地址，确认继续重启并升级？"
      @ok="confirmApply"
      @cancel="confirmApplyOpen = false"
    />
  </section>
</template>

<style scoped>
/* 「更新」是子组件，父组件 SettingsDialog 的 scoped `.group h3` 不会命中它内部的 h3
   （只有子组件根元素带父作用域 id），必须自己写一份 —— 否则本标题会退回浏览器默认 h3
   （更大、非大写、颜色不同），与其它分组标题不一致。 */
.update h3 { margin: 0 0 10px; font-size: var(--fs-12); font-weight: 600; color: var(--text-faint); letter-spacing: 0.3px; }
.update-card { background: var(--surface); border: 1px solid var(--border); border-radius: 6px; padding: 10px 12px; margin-bottom: 12px; }
.update .meta { color: var(--text-dim); font-size: var(--fs-12); margin: 0 0 4px; }
.update .status { color: var(--text); font-size: var(--fs-13); font-weight: 600; margin: 0 0 8px; }
.update .warn { color: var(--warning); font-size: var(--fs-12); margin: 0 0 8px; word-break: break-all; max-height: 160px; overflow: auto; }
.update .bar { position: relative; height: 18px; background: var(--surface-hover); border-radius: 4px; overflow: hidden; margin: 0 0 8px; }
.update .bar .fill { height: 100%; background: var(--accent); transition: width 200ms linear; }
.update .bar.indet .fill { width: 30%; animation: update-indet 1.2s ease-in-out infinite; }
@keyframes update-indet { 0% { margin-left: -30%; } 100% { margin-left: 100%; } }
.update .bar .pct { position: absolute; inset: 0; display: flex; align-items: center; justify-content: center; font-size: var(--fs-12); color: var(--text); }
.update details { margin: 0 0 8px; }
.update details summary { cursor: pointer; color: var(--text-dim); font-size: var(--fs-12); }
.update details .meta { color: var(--text-dim); font-size: var(--fs-12); margin: 6px 0 4px; }
.update .notes-md {
  max-height: 240px;
  overflow: auto;
  font-size: var(--fs-12);
  line-height: 1.55;
  color: var(--text-dim);
  background: var(--bg-elev);
  border: 1px solid var(--border);
  border-radius: 5px;
  padding: 8px 10px;
  margin: 4px 0 0;
  word-break: break-word;
}
.update .notes-md :deep(h4),
.update .notes-md :deep(h5) { margin: 8px 0 4px; font-size: var(--fs-12); font-weight: 600; color: var(--text); }
.update .notes-md :deep(h4:first-child),
.update .notes-md :deep(h5:first-child) { margin-top: 0; }
.update .notes-md :deep(p) { margin: 0 0 6px; }
.update .notes-md :deep(p:last-child) { margin-bottom: 0; }
.update .notes-md :deep(ul),
.update .notes-md :deep(ol) { margin: 0 0 6px; padding-left: 18px; }
.update .notes-md :deep(li) { margin: 2px 0; }
.update .notes-md :deep(strong) { color: var(--text); font-weight: 600; }
.update .notes-md :deep(blockquote) { margin: 4px 0 6px; padding: 4px 8px; border-left: 2px solid var(--accent); background: var(--surface); border-radius: 0 4px 4px 0; }
.update .notes-md :deep(code) { font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace; font-size: var(--fs-11); background: var(--surface); border: 1px solid var(--border); border-radius: 3px; padding: 0 4px; color: var(--text); }
.update .notes-md :deep(pre) { margin: 4px 0 6px; padding: 6px 8px; background: var(--surface); border: 1px solid var(--border); border-radius: 4px; overflow: auto; }
.update .notes-md :deep(pre code) { background: none; border: none; padding: 0; }
.update .notes-md :deep(a) { color: var(--accent); text-decoration: none; word-break: break-all; }
.update .notes-md :deep(a:hover) { text-decoration: underline; }
.update .btns { display: flex; flex-wrap: wrap; gap: 8px; margin: 0; }
/* 与 SettingsDialog 的 .field 同一套列宽：标签列固定 108px，所有控件左边界对齐。
   选择器用 label[for] 限定，否则「自动检查更新」那个复选框 label 也会被撑到 108px 而换行。 */
.update .field { display: flex; align-items: center; gap: 10px; margin-bottom: 8px; }
.update .field:last-child { margin-bottom: 0; }
.update .field > label[for] { flex: 0 0 108px; color: var(--text-dim); font-size: var(--fs-13); white-space: nowrap; }
.update .field select, .update .field input[type="text"], .update .field input:not([type]) { flex: 1 1 auto; min-width: 0; background-color: var(--surface); }
/* 子组件里没有父作用域的 .check 规则，这里补一份，让复选框行与其它设置行同字号 */
.update .field .check { display: inline-flex; align-items: center; gap: 6px; color: var(--text); font-size: var(--fs-13); cursor: pointer; }
.update .link { background: none; border: none; color: var(--accent); cursor: pointer; font-size: var(--fs-13); padding: 0; height: auto; }
</style>
