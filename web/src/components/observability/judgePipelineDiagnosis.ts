import type { TraceSpan } from '../../api'

export const JUDGE_STUCK_AFTER_MS = 60_000

export type JudgePipelineStep = {
  key: string
  label: string
  span?: TraceSpan
  count: number
  state: 'observed' | 'error' | 'missing'
}

export type JudgePipelineDiagnosis = {
  steps: JudgePipelineStep[]
  latestSpan?: TraceSpan
  waitingMs: number
  pendingLabel?: string
  message: string
  severity: 'info' | 'warning' | 'error' | 'complete'
}

const stepDefinitions = [
  { key: 'submission', label: '提交创建', matches: ['judge.submission.create'] },
  { key: 'outbox', label: 'Outbox 发布并获 Broker 确认', matches: ['judge.outbox.publish'] },
  { key: 'worker', label: 'Worker 接收判题任务', matches: ['judge.worker.task'] },
  {
    key: 'worker_result',
    label: 'Worker 发布结果或重试',
    matches: ['judge.worker.result.publish', 'judge.worker.retry.publish'],
  },
  { key: 'result_consume', label: 'Judge 消费结果', matches: ['judge.result.consume'] },
  {
    key: 'result_apply',
    label: 'Judge 事务应用结果',
    matches: ['judge.result.apply', 'judge.result.transaction'],
  },
] as const

const relevantSpanNames = new Set<string>(stepDefinitions.flatMap((step) => [...step.matches]))

function spanEnd(span: TraceSpan): number {
  const start = Date.parse(span.started_at)
  const duration = Number.isFinite(span.duration_ms) ? Math.max(0, span.duration_ms) : 0
  return Number.isFinite(start) ? start + duration : 0
}

function hasError(span: TraceSpan): boolean {
  return span.status === 'STATUS_CODE_ERROR'
}

function expectedAfter(span: TraceSpan): string | undefined {
  switch (span.name) {
    case 'judge.submission.create':
      return 'Outbox 发布'
    case 'judge.outbox.publish':
      return 'Worker 接收任务'
    case 'judge.worker.task':
      return 'Worker 发布结果或重试'
    case 'judge.worker.retry.publish':
      return 'Worker 重新接收任务'
    case 'judge.worker.result.publish':
      return 'Judge 消费结果'
    case 'judge.result.consume':
      return 'Judge 事务应用结果'
    default:
      return undefined
  }
}

export function buildJudgePipelineDiagnosis(
  spans: TraceSpan[],
  nowMs = Date.now(),
  stuckAfterMs = JUDGE_STUCK_AFTER_MS,
): JudgePipelineDiagnosis | undefined {
  const judgeSpans = spans.filter(
    (span) => relevantSpanNames.has(span.name) && Number.isFinite(Date.parse(span.started_at)),
  )
  if (!judgeSpans.length) return undefined

  // Judge spans may overlap: worker.task contains result.publish as a child.
  // The most recently started stage is therefore more useful than the latest
  // span to finish for identifying the next expected checkpoint.
  const ordered = [...judgeSpans].sort((left, right) => {
    const startDifference = Date.parse(left.started_at) - Date.parse(right.started_at)
    return startDifference || left.span_id.localeCompare(right.span_id)
  })
  const latestSpan = ordered[ordered.length - 1]
  const latestEnd = spanEnd(latestSpan)
  const waitingMs = Math.max(0, nowMs - latestEnd)
  const steps = stepDefinitions.map<JudgePipelineStep>((definition) => {
    const matching = ordered.filter((span) =>
      (definition.matches as readonly string[]).includes(span.name),
    )
    const span = matching.at(-1)
    return {
      key: definition.key,
      label: definition.label,
      span,
      count: matching.length,
      state: span ? (hasError(span) ? 'error' : 'observed') : 'missing',
    }
  })

  if (hasError(latestSpan)) {
    return {
      steps,
      latestSpan,
      waitingMs,
      message: '最近观测到的阶段报错，请选择该阶段查看关联日志。',
      severity: 'error',
    }
  }

  if (latestSpan.name === 'judge.result.apply' || latestSpan.name === 'judge.result.transaction') {
    return {
      steps,
      latestSpan,
      waitingMs,
      message: '已观测到 Judge 结果事务阶段；可查看该阶段日志确认处理结果。',
      severity: 'complete',
    }
  }

  const pendingLabel = expectedAfter(latestSpan)
  if (!pendingLabel) {
    return {
      steps,
      latestSpan,
      waitingMs,
      message: '已显示最近观测阶段；后续阶段需结合关联日志确认。',
      severity: 'info',
    }
  }

  const latestText =
    latestSpan.name === 'judge.outbox.publish'
      ? 'Outbox 发布已收到 RabbitMQ Publisher Confirm，但这不代表消息已路由到目标队列；目前尚未看到 Worker 接收 Span。可能与队列路由、Worker 消费者或观测数据缺失有关。'
      : `尚未观察到「${pendingLabel}」阶段。可能是处理仍在进行、相关服务或队列异常，也可能是 Trace 数据未完整导出。`
  const stale = waitingMs >= stuckAfterMs
  return {
    steps,
    latestSpan,
    waitingMs,
    pendingLabel,
    message: stale
      ? `${latestText} 已等待 ${formatDuration(waitingMs)}，建议查看最近阶段日志并核对 RabbitMQ 队列与消费者状态。`
      : `${latestText} 当前等待 ${formatDuration(waitingMs)}。`,
    severity: stale ? 'warning' : 'info',
  }
}

export function latestJudgeSpanId(spans: TraceSpan[]): string {
  return (
    [...spans]
      .filter(
        (span) => relevantSpanNames.has(span.name) && Number.isFinite(Date.parse(span.started_at)),
      )
      .sort((left, right) => {
        const startDifference = Date.parse(left.started_at) - Date.parse(right.started_at)
        return startDifference || left.span_id.localeCompare(right.span_id)
      })
      .at(-1)?.span_id || ''
  )
}

export function formatDuration(durationMs: number): string {
  const seconds = Math.floor(Math.max(0, durationMs) / 1000)
  if (seconds < 60) return `${seconds} 秒`
  const minutes = Math.floor(seconds / 60)
  const remainder = seconds % 60
  if (minutes < 60) return remainder ? `${minutes} 分 ${remainder} 秒` : `${minutes} 分钟`
  const hours = Math.floor(minutes / 60)
  return `${hours} 小时 ${minutes % 60} 分`
}
