<template>
  <section v-if="diagnosis" class="judge-pipeline-diagnosis" aria-label="判题阶段诊断">
    <header class="judge-pipeline-heading">
      <div>
        <h4>判题阶段检查</h4>
        <p>基于当前 Trace 已导出的 Span；缺失阶段是排查线索，不能单独证明消息丢失。</p>
      </div>
      <span class="judge-diagnosis-badge" :class="`diagnosis-${diagnosis.severity}`">
        {{ severityLabel(diagnosis.severity) }}
      </span>
    </header>
    <ol class="judge-pipeline-steps">
      <li
        v-for="step in diagnosis.steps"
        :key="step.key"
        :class="[
          `step-${step.state}`,
          { 'step-latest': step.span?.span_id === diagnosis.latestSpan?.span_id },
        ]"
      >
        <button
          v-if="step.span"
          type="button"
          class="judge-pipeline-step-button"
          :aria-label="`${step.label}，选择查看关联日志`"
          @click="$emit('select', step.span.span_id)"
        >
          <span class="judge-step-indicator" aria-hidden="true"></span>
          <span class="judge-step-label">{{ step.label }}</span>
          <span class="judge-step-detail">
            {{ step.state === 'error' ? '异常' : '已观测'
            }}<template v-if="step.count > 1"> · {{ step.count }} 次</template>
          </span>
        </button>
        <div v-else class="judge-pipeline-step-button step-not-seen">
          <span class="judge-step-indicator" aria-hidden="true"></span>
          <span class="judge-step-label">{{ step.label }}</span>
          <span class="judge-step-detail">未观察到</span>
        </div>
      </li>
    </ol>
    <p class="judge-pipeline-message" :class="`message-${diagnosis.severity}`" role="status">
      {{ diagnosis.message }}
    </p>
  </section>
</template>

<script setup lang="ts">
  import { computed, onMounted, onUnmounted, ref } from 'vue'
  import type { TraceSpan } from '../../api'
  import { buildJudgePipelineDiagnosis } from './judgePipelineDiagnosis'

  const props = defineProps<{ spans: TraceSpan[] }>()
  defineEmits<{ select: [spanId: string] }>()
  const now = ref(Date.now())
  let timer: ReturnType<typeof setInterval> | undefined
  const diagnosis = computed(() => buildJudgePipelineDiagnosis(props.spans, now.value))

  function severityLabel(severity: NonNullable<typeof diagnosis.value>['severity']) {
    return {
      info: '进行中',
      warning: '疑似等待过久',
      error: '阶段异常',
      complete: '已到结果事务',
    }[severity]
  }

  onMounted(() => {
    timer = setInterval(() => (now.value = Date.now()), 1000)
  })
  onUnmounted(() => {
    if (timer) clearInterval(timer)
  })
</script>
