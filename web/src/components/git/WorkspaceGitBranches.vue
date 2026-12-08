<script setup>
// WorkspaceGitBranches 是 Git 面板的「分支」子页：本地/远端分支列表、切分支、
// 新建分支，以及分支关闭管理——已合并的分支可以直接删；没合并的要用强制删除
// （那条会连没合并的提交一起丢，所以先二次确认，命令还要再过一次审批卡）。
import { computed, onMounted, ref, watch } from 'vue'
import { api } from '../../api.js'
import { ago } from '../../format.js'

const props = defineProps({
  thread: { type: Object, default: null },
  busy: { type: Boolean, default: false },
  // refreshToken：父面板那边有写操作落地时 +1，这里跟着重拉分支列表。
  refreshToken: { type: Number, default: 0 },
})
const emit = defineEmits(['op'])

const branches = ref([])
const newBranch = ref('')
const error = ref('')
let gen = 0

const localBranches = computed(() => branches.value.filter(b => !b.remote))
const remoteBranches = computed(() => branches.value.filter(b => b.remote))

async function loadBranches() {
  const th = props.thread
  if (!th?.id) return
  const g = ++gen
  try {
    const r = await api('GET', `/api/acp/threads/${th.id}/git/branches`)
    if (g !== gen) return
    branches.value = r.branches || []
    error.value = ''
  } catch (e) {
    if (g !== gen) return
    error.value = e.message || String(e)
  }
}

// removeBranch：删分支。已合并的直接删；没合并的强制删（会丢提交，先确认）。
function removeBranch(b, force) {
  const tip = force
    ? `强制删除分支「${b.name}」？上面还没合并的提交会一起没了。`
    : `删除分支「${b.name}」？`
  if (!confirm(tip)) return
  emit('op', { op: force ? 'forceDeleteBranch' : 'deleteBranch', arg: b.name })
}

onMounted(loadBranches)

watch(() => props.thread?.id, () => {
  branches.value = []
  loadBranches()
})

watch(() => props.refreshToken, loadBranches)
</script>

<template>
  <section class="wg-sec" aria-label="分支">
    <h3 class="wg-sec-title">分支</h3>
    <p v-if="error" class="wgp-status is-error" role="alert">{{ error }}</p>
    <div v-if="!localBranches.length && !remoteBranches.length" class="wgp-status">还没有分支信息。</div>
    <div v-for="b in localBranches" :key="'l-' + b.name" class="wg-branch-row" :class="{ on: b.current }">
      <span class="wg-branch-name" :title="b.name">{{ b.name }}</span>
      <span v-if="b.current" class="wgp-tag is-current">当前</span>
      <span v-if="b.merged && !b.current" class="wgp-tag is-ok">已合并</span>
      <span v-if="b.last" class="meta mono">{{ b.last }}</span>
      <span class="meta">{{ ago(b.date) }}</span>
      <button v-if="!b.current" type="button" class="btn sm"
              :aria-label="'切换到分支 ' + b.name" title="切换到这个分支" :disabled="busy"
              @click="emit('op', { op: 'checkout', arg: b.name })">切换</button>
      <button v-if="!b.current && b.merged" type="button" class="btn sm danger"
              :aria-label="'删除分支 ' + b.name" title="删除这个已合并的分支" :disabled="busy"
              @click="removeBranch(b, false)">删除</button>
      <button v-if="!b.current && !b.merged" type="button" class="btn sm danger"
              :aria-label="'强制删除分支 ' + b.name" title="强制删除（未合并的提交会丢）" :disabled="busy"
              @click="removeBranch(b, true)">强制删除</button>
    </div>
    <div v-for="b in remoteBranches" :key="'r-' + b.name" class="wg-branch-row is-remote">
      <span class="wg-branch-name" :title="b.name">{{ b.name }}</span>
      <span class="wgp-tag">远端</span>
      <span v-if="b.last" class="meta mono">{{ b.last }}</span>
      <span class="meta">{{ ago(b.date) }}</span>
    </div>
    <p class="wgp-hint">远端分支只读：这里只能切到本地分支，也不能删远端分支。</p>
  </section>

  <section class="wg-sec" aria-label="新建分支">
    <h3 class="wg-sec-title">新建分支</h3>
    <div class="wgp-form">
      <input v-model="newBranch" aria-label="新分支名称" placeholder="feature/xxx"
             :disabled="busy" @keyup.enter="emit('op', { op: 'createBranch', arg: newBranch.trim() })">
      <button type="button" class="btn sm primary" :disabled="!newBranch.trim() || busy"
              aria-label="新建并切换分支" title="新建并切换到这个分支"
              @click="emit('op', { op: 'createBranch', arg: newBranch.trim() })">新建并切换</button>
    </div>
    <p class="wgp-hint">写操作要先在审批卡上批准，才会在仓库里落地。</p>
  </section>
</template>

<style scoped src="./git-panel.css"></style>
