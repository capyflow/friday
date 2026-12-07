<script setup>
// 手机端审批卡（授权 / 问答两种）。与桌面 ApprovalCards 同一组接口与判定，
// 版式压成一条竖卡：标题 → 详情 → 动作。选项一律中性底色，不替用户推荐答案。
import { computed, ref } from 'vue'
import { decide, choose, chooseMany, answerText, deciding } from '../approvals.js'

const props = defineProps({
  item: { type: Object, required: true },
  // 跨会话清单里要标出来自哪条会话；会话内联时不重复占一行
  showFrom: { type: Boolean, default: false },
})

const text = ref('')
const picked = ref([])
const isQ = computed(() => props.item.kind === 'question')
const busy = computed(() => deciding.has(props.item.id))
const multi = computed(() => isQ.value && !!props.item.multiSelect)
const multiHint = computed(() => isQ.value && !props.item.multiSelect &&
  (props.item.questions || []).some(g => g.multiSelect))

function toggle(id) {
  if (busy.value) return
  const i = picked.value.indexOf(id)
  if (i >= 0) picked.value.splice(i, 1)
  else picked.value.push(id)
}
</script>

<template>
  <div class="m-approval" :class="{ 'is-q': isQ }" role="group"
       :aria-label="(isQ ? '提问' : '审批') + '：' + (item.summary || item.tool || '')">
    <div class="m-approval-head">
      <span class="m-approval-title">⚠️ {{ item.summary || item.tool || '待审批' }}</span>
      <span v-if="showFrom && item.threadTitle" class="m-approval-from">{{ item.threadTitle }}</span>
    </div>

    <template v-if="isQ">
      <ol v-if="(item.questions || []).length" class="m-approval-qs">
        <li v-for="(g, gi) in item.questions" :key="gi">
          <b v-if="g.header">{{ g.header }}</b>
          <p v-if="g.question">{{ g.question }}</p>
        </li>
      </ol>
      <pre v-else-if="item.detail" class="m-approval-detail">{{ item.detail }}</pre>
      <p v-if="multiHint" class="m-approval-note">这题标了可多选，但选项是逐条独立的——点一项就是答案。</p>

      <div v-if="(item.options || []).length" class="m-approval-acts">
        <template v-if="multi">
          <button v-for="o in item.options" :key="o.id" type="button" class="m-btn small"
                  :class="{ on: picked.includes(o.id) }" :disabled="busy" @click="toggle(o.id)">{{ o.name }}</button>
          <button type="button" class="m-btn primary small" :disabled="busy || !picked.length"
                  @click="chooseMany(item, picked)">提交所选（{{ picked.length }}）</button>
        </template>
        <template v-else>
          <button v-for="o in item.options" :key="o.id" type="button" class="m-btn small"
                  :disabled="busy" @click="choose(item, o.id)">{{ o.name }}</button>
        </template>
      </div>

      <div v-if="item.allowText" class="m-approval-text">
        <textarea v-model="text" rows="2" maxlength="4000" :disabled="busy"
                  :placeholder="item.textPlaceholder || '也可以直接输入你的答案…'"></textarea>
        <button type="button" class="m-btn small" :disabled="busy || !text.trim()"
                @click="answerText(item, text)">提交答案</button>
      </div>
    </template>

    <template v-else>
      <pre v-if="item.detail" class="m-approval-detail">{{ item.detail }}</pre>
      <div class="m-approval-acts">
        <button type="button" class="m-btn small" :disabled="busy" @click="decide(item, false, false)">拒绝</button>
        <button type="button" class="m-btn small" :disabled="busy" @click="decide(item, true, true)">批准并记住</button>
        <button type="button" class="m-btn primary small" :disabled="busy" @click="decide(item, true, false)">批准</button>
      </div>
    </template>
  </div>
</template>
