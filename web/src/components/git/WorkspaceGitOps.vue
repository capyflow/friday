<script setup>
// WorkspaceGitOps 是 Git 面板的「记录」子页：写操作一条条列出来（状态、输出），
// 还在等批准或还在跑的可以点「停止」。
import { opLabel, stateLabel } from './git-labels.js'

defineProps({
  ops: { type: Array, default: () => [] },
})
const emit = defineEmits(['stop'])

const ACTIVE = ['awaiting', 'running']

function isActiveOp(o) {
  return ACTIVE.includes(o?.state)
}
</script>

<template>
  <section class="wg-sec" aria-label="操作记录">
    <h3 class="wg-sec-title">操作记录 <span class="meta">{{ ops.length }}</span></h3>
    <div v-if="!ops.length" class="wgp-status">还没有提交过 Git 写操作。</div>
    <div v-for="o in ops" :key="o.id" class="wg-op">
      <div class="wg-op-head">
        <span class="wg-op-name">{{ o.arg ? opLabel(o.op) + ' · ' + o.arg : opLabel(o.op) }}</span>
        <span class="wg-state" :class="'st-' + o.state">{{ stateLabel(o.state) }}</span>
        <button v-if="isActiveOp(o)" type="button" class="btn sm danger"
                :aria-label="'停止 ' + opLabel(o.op)" title="停止这次操作"
                @click="emit('stop', o)">停止</button>
      </div>
      <div v-if="o.message" class="wg-op-msg">{{ o.message }}</div>
      <pre v-if="o.output" class="wgp-out">{{ o.output }}</pre>
    </div>
  </section>
</template>

<style scoped src="./git-panel.css"></style>
