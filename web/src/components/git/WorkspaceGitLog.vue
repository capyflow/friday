<script setup>
// WorkspaceGitLog 是 Git 面板的「历史」子页：最近若干条提交，点开看正文。
import { onMounted, ref, watch } from 'vue'
import { api } from '../../api.js'
import { ago } from '../../format.js'

const props = defineProps({
  thread: { type: Object, default: null },
  // refreshToken：父面板那边有写操作落地时 +1，这里跟着重拉历史。
  refreshToken: { type: Number, default: 0 },
})

const commits = ref([])
const expanded = ref({})
let gen = 0

async function loadLog() {
  const th = props.thread
  if (!th?.id) return
  const g = ++gen
  try {
    const r = await api('GET', `/api/acp/threads/${th.id}/git/log?limit=30`)
    if (g !== gen) return
    commits.value = r.commits || []
  } catch (e) {
    if (g !== gen) return
    commits.value = []
  }
}

function toggleBody(hash) {
  expanded.value = { ...expanded.value, [hash]: !expanded.value[hash] }
}

onMounted(loadLog)

watch(() => props.thread?.id, () => {
  commits.value = []
  expanded.value = {}
  loadLog()
})

watch(() => props.refreshToken, loadLog)
</script>

<template>
  <section class="wg-sec" aria-label="提交历史">
    <h3 class="wg-sec-title">提交历史 <span class="meta">{{ commits.length }}</span></h3>
    <div v-if="!commits.length" class="wgp-status">还没有提交历史。</div>
    <div v-for="c in commits" :key="c.hash" class="wg-commit">
      <button type="button" class="wg-commit-head" :aria-expanded="!!expanded[c.hash]"
              :aria-label="'提交 ' + (c.subject || c.short)"
              @click="toggleBody(c.hash)">
        <span class="wg-commit-sub">{{ c.subject || '(没有提交信息)' }}</span>
        <span class="wg-commit-meta mono">{{ c.short }} · {{ c.author }} · {{ ago(c.date) }}</span>
      </button>
      <pre v-if="expanded[c.hash] && c.body" class="wgp-out">{{ c.body }}</pre>
    </div>
  </section>
</template>

<style scoped src="./git-panel.css"></style>
