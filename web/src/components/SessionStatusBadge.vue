<script setup>
// 会话状态徽标：桌面侧栏、手机列表、会话头共用同一套形状与配色。
// 状态本身由 sessionStatus.js 判定，这里只管怎么画——文案里已经带着语义，
// 颜色只是加速识别，不单独承载信息（色弱也能靠字读出来）。
const props = defineProps({
  status: { type: Object, required: true },
  // desktop：侧栏/列表用的胶囊；mobile：手机列表用的紧凑版
  variant: { type: String, default: 'desktop' },
  // 执行中已用时（秒）：>0 才显示，侧栏计时由调用方每秒/每三十秒更新
  elapsed: { type: Number, default: 0 },
})

function clock(s) {
  const n = Math.max(0, Math.round(s || 0))
  if (n < 60) return n + 's'
  return Math.floor(n / 60) + ':' + String(n % 60).padStart(2, '0')
}
</script>

<template>
  <span v-if="status && status.id !== 'idle'" class="ss-badge"
        :class="['st-' + status.tone, { 'ss-mobile': variant === 'mobile' }]"
        :title="status.detail || status.label" :aria-label="status.label + (status.detail ? '：' + status.detail : '')">
    <i class="ss-dot" aria-hidden="true"></i>
    <span class="ss-label">{{ status.label }}</span>
    <span v-if="status.id === 'running' && props.elapsed > 0" class="ss-time">{{ clock(props.elapsed) }}</span>
  </span>
</template>
