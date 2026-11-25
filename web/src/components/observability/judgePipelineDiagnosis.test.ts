import { describe, expect, it } from 'vitest'
import type { TraceSpan } from '../../api'
import {
  buildJudgePipelineDiagnosis,
  JUDGE_STUCK_AFTER_MS,
  latestJudgeSpanId,
} from './judgePipelineDiagnosis'

const baseTime = Date.parse('2026-11-22T00:00:00.000Z')

function span(name: string, offsetMs: number, status = 'STATUS_CODE_UNSET'): TraceSpan {
  return {
    span_id: name.replaceAll('.', '').padEnd(16, '0').slice(0, 16),
    service_name: name.startsWith('judge.worker') ? 'judge-worker' : 'judge-service',
    name,
    kind: 'SPAN_KIND_INTERNAL',
    started_at: new Date(baseTime + offsetMs).toISOString(),
    duration_ms: 10,
    status,
    attributes: {},
    events: [],
    links: [],
  }
}

describe('判题 Trace 阶段诊断', () => {
  it('Outbox 已获发布确认但 Worker 尚未出现时，先显示等待和可能原因', () => {
    const diagnosis = buildJudgePipelineDiagnosis(
      [span('judge.submission.create', 0), span('judge.outbox.publish', 100)],
      baseTime + 1_000,
    )

    expect(diagnosis?.severity).toBe('info')
    expect(diagnosis?.pendingLabel).toBe('Worker 接收任务')
    expect(diagnosis?.message).toContain('Publisher Confirm')
    expect(diagnosis?.message).toContain('不代表消息已路由到目标队列')
    expect(diagnosis?.message).toContain('队列路由')
    expect(diagnosis?.steps.find((step) => step.key === 'worker')?.state).toBe('missing')
  })

  it('Outbox 后长期没有 Worker Span 时提示疑似队列或消费者异常并给出日志排查方向', () => {
    const diagnosis = buildJudgePipelineDiagnosis(
      [span('judge.submission.create', 0), span('judge.outbox.publish', 100)],
      baseTime + 100 + JUDGE_STUCK_AFTER_MS + 11,
    )

    expect(diagnosis?.severity).toBe('warning')
    expect(diagnosis?.message).toContain('建议查看最近阶段日志')
    expect(diagnosis?.message).toContain('RabbitMQ 队列与消费者状态')
  })

  it('Worker task 和其子级结果发布 Span 重叠时，按阶段开始顺序识别结果消费缺口', () => {
    const diagnosis = buildJudgePipelineDiagnosis(
      [
        span('judge.outbox.publish', 0),
        span('judge.worker.task', 100),
        span('judge.worker.result.publish', 1_000),
      ],
      baseTime + 2_000,
    )

    expect(diagnosis?.latestSpan?.name).toBe('judge.worker.result.publish')
    expect(diagnosis?.pendingLabel).toBe('Judge 消费结果')
  })

  it('识别重试发布后仍等待 Worker 再次接收，不将 Trace 缺失断定为丢消息', () => {
    const diagnosis = buildJudgePipelineDiagnosis(
      [span('judge.worker.retry.publish', 500)],
      baseTime + JUDGE_STUCK_AFTER_MS + 600,
    )

    expect(diagnosis?.pendingLabel).toBe('Worker 重新接收任务')
    expect(diagnosis?.message).toContain('Trace 数据未完整导出')
  })

  it('结果事务成功到达后不再报告下游消息等待', () => {
    const diagnosis = buildJudgePipelineDiagnosis(
      [
        span('judge.worker.result.publish', 0),
        span('judge.result.consume', 100),
        span('judge.result.apply', 200),
        span('judge.result.transaction', 300),
      ],
      baseTime + 500,
    )

    expect(diagnosis?.severity).toBe('complete')
    expect(diagnosis?.pendingLabel).toBeUndefined()
  })

  it('最近阶段出现错误时直接显示阶段异常', () => {
    const diagnosis = buildJudgePipelineDiagnosis(
      [span('judge.outbox.publish', 0, 'STATUS_CODE_ERROR')],
      baseTime + 100,
    )

    expect(diagnosis?.severity).toBe('error')
    expect(diagnosis?.message).toContain('关联日志')
  })

  it('默认选中时间上最近的判题阶段，而不是固定跳到 Outbox', () => {
    const spans = [
      span('judge.outbox.publish', 100),
      span('judge.worker.task', 200),
      span('judge.worker.result.publish', 300),
    ]

    expect(latestJudgeSpanId(spans)).toBe(spans[2].span_id)
  })

  it('忽略时间戳无效的阶段，避免误报超时', () => {
    const invalid = { ...span('judge.outbox.publish', 0), started_at: 'invalid' }

    expect(
      buildJudgePipelineDiagnosis([invalid], baseTime + JUDGE_STUCK_AFTER_MS * 10),
    ).toBeUndefined()
    expect(latestJudgeSpanId([invalid])).toBe('')
  })
})
