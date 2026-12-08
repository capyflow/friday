<script setup>
// WorkspaceGitWorktrees 是 Git 面板的「Worktree」子页：同一个仓库的多份检出。
// 列表里第一条是主工作区（就是这个会话所在的那份），后面是额外加出来的。
// 新增的目录落在仓库旁边的 <仓库名>-worktrees/<目录名> 下（位置由后端算），
// 分支留空就按目录名开一个新分支；移除时目录里有未提交的改动会被 git 拒绝。
import { onMounted, ref, watch } from 'vue'
import { api } from '../../api.js'

const props = defineProps({
  thread: { type: Object, default: null },
  busy: { type: Boolean, default: false },
  // refreshToken：父面板那边有写操作落地时 +1，这里跟着重拉 worktree 列表。
  refreshToken: { type: Number, default: 0 },
})
const emit = defineEmits(['op'])

const worktrees = ref([])
const name = ref('')
const branch = ref('')
const error = ref('')
let gen = 0

async function loadWorktrees() {
  const th = props.thread
  if (!th?.id) return
  const g = ++gen
  try {
    const r = await api('GET', `/api/acp/threads/${th.id}/git/worktrees`)
    if (g !== gen) return
    worktrees.value = r.worktrees || []
    error.value = ''
  } catch (e) {
    if (g !== gen) return
    error.value = e.message || String(e)
  }
}

// addWorktree：新增一份检出。目录名必填，分支留空就按目录名开新分支。
function addWorktree() {
  const n = name.value.trim()
  if (!n) return
  emit('op', { op: 'addWorktree', params: { name: n, branch: branch.value.trim() } })
}

// removeWorktree：移除一份额外的工作区。目录里有改动时 git 自己会拒绝。
function removeWorktree(w) {
  if (!confirm(`移除 worktree「${w.path}」？目录里的改动会一起没了。`)) return
  emit('op', { op: 'removeWorktree', arg: w.path })
}

onMounted(loadWorktrees)

watch(() => props.thread?.id, () => {
  worktrees.value = []
  loadWorktrees()
})

watch(() => props.refreshToken, loadWorktrees)
</script>

<template>
  <section class="wg-sec" aria-label="Worktree">
    <h3 class="wg-sec-title">Worktree <span class="meta">{{ worktrees.length }}</span></h3>
    <p v-if="error" class="wgp-status is-error" role="alert">{{ error }}</p>
    <div v-if="!worktrees.length" class="wgp-status">还没有 worktree 信息。</div>
    <div v-for="w in worktrees" :key="w.path" class="wg-wt">
      <div class="wg-wt-head">
        <span class="wg-wt-path" :title="w.path">{{ w.path }}</span>
        <button v-if="!w.primary" type="button" class="btn sm danger"
                :aria-label="'移除 worktree ' + w.path" title="移除这份检出" :disabled="busy"
                @click="removeWorktree(w)">移除</button>
      </div>
      <div class="wg-wt-tags">
        <span v-if="w.primary" class="wgp-tag is-current">主工作区</span>
        <span v-if="w.detached" class="wgp-tag is-warn">游离 HEAD</span>
        <span v-if="w.branch" class="wgp-tag">{{ w.branch }}</span>
        <span v-if="w.locked" class="wgp-tag is-warn">已锁定</span>
        <span v-if="w.prunable" class="wgp-tag is-danger">可清理</span>
        <span v-if="w.head" class="meta mono">{{ w.head.slice(0, 7) }}</span>
      </div>
    </div>
    <p class="wgp-hint">同一仓库的多份检出：主工作区不能移除；有未提交改动的那份 git 也会拒绝移除。</p>
  </section>

  <section class="wg-sec" aria-label="新增 worktree">
    <h3 class="wg-sec-title">新增 worktree</h3>
    <div class="wgp-form wgp-form-col">
      <div class="wgp-form">
        <input v-model="name" aria-label="worktree 目录名" placeholder="目录名，如 side"
               :disabled="busy" @keyup.enter="addWorktree">
        <input v-model="branch" aria-label="worktree 分支名" placeholder="分支名（可留空）"
               :disabled="busy" @keyup.enter="addWorktree">
      </div>
      <div class="wgp-form">
        <button type="button" class="btn sm primary" :disabled="!name.trim() || busy"
                aria-label="新增 worktree" title="在仓库旁边建一份新的检出"
                @click="addWorktree">新增</button>
        <span class="meta">建在仓库旁边的 &lt;仓库名&gt;-worktrees/ 下。</span>
      </div>
    </div>
    <p class="wgp-hint">分支已存在就检出那份代码，不存在就为它新建一个分支。</p>
  </section>
</template>

<style scoped src="./git-panel.css"></style>
