<script setup>
// WorkspaceGitChanges 是 Git 面板的「改动」子页：工作区改动文件（可暂存/取消暂存）
// 与提交框。改动数据由父面板统一拉，写操作交给父面板排队等审批。
import { computed, ref } from 'vue'

const props = defineProps({
  status: { type: Object, default: null },
  busy: { type: Boolean, default: false },
})
const emit = defineEmits(['op'])

const commitMsg = ref('')

const files = computed(() => props.status?.files || [])

// statusLabel：后端给的是两字符 porcelain 位（X=暂存区，Y=工作区），
// 这里翻译成中文；? 是未跟踪，冲突单独说。
function statusLabel(s) {
  const xy = String(s || '')
  if (xy.includes('?')) return '未跟踪'
  if (xy.includes('U')) return '冲突'
  if (xy.includes('A')) return '新增'
  if (xy.includes('D')) return '删除'
  if (xy.includes('M')) return '修改'
  return '变更'
}

function statusClass(s) {
  const xy = String(s || '')
  if (xy.includes('?')) return 'is-untracked'
  if (xy.includes('U')) return 'is-conflict'
  if (xy.includes('A')) return 'is-added'
  if (xy.includes('D')) return 'is-deleted'
  return 'is-modified'
}
</script>

<template>
  <section class="wg-sec" aria-label="改动文件">
    <h3 class="wg-sec-title">改动文件 <span class="meta">{{ files.length }}</span></h3>
    <div v-if="!files.length" class="wgp-status">工作区是干净的，没有改动文件。</div>
    <div v-for="f in files" :key="f.path" class="wg-file">
      <span class="wg-badge" :class="statusClass(f.status)" :title="'git 状态 ' + f.status">
        {{ statusLabel(f.status) }}
      </span>
      <span class="wg-path" :title="f.path">{{ f.path }}</span>
      <button v-if="f.stage === 'staged'" type="button" class="btn sm"
              :aria-label="'取消暂存 ' + f.path" title="取消暂存" :disabled="busy"
              @click="emit('op', { op: 'unstage', arg: f.path })">取消暂存</button>
      <button v-else-if="f.stage === 'unstaged' || f.stage === 'both'" type="button" class="btn sm"
              :aria-label="'暂存 ' + f.path" title="暂存" :disabled="busy"
              @click="emit('op', { op: 'stage', arg: f.path })">暂存</button>
    </div>
  </section>

  <section class="wg-sec" aria-label="提交">
    <h3 class="wg-sec-title">提交</h3>
    <textarea v-model="commitMsg" rows="3" aria-label="提交信息" placeholder="写清楚这次改了什么"
              :disabled="busy"></textarea>
    <div class="wgp-form">
      <button type="button" class="btn sm primary" :disabled="!commitMsg.trim() || busy"
              aria-label="提交改动" title="提交已暂存的改动"
              @click="emit('op', { op: 'commit', arg: commitMsg.trim() })">提交</button>
      <span class="meta">提交的是已暂存的改动。</span>
    </div>
  </section>
</template>

<style scoped src="./git-panel.css"></style>
