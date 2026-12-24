// 账号指纹测试的数据类型，对应 fork 自己的端点：
//   GET  /admin/kong/fingerprint/targets
//   POST /admin/accounts/:id/kong-fingerprint-test（SSE）

/** 一个可选的目标模型。 */
export interface FingerprintTarget {
  model: string
  display_name: string
}

/** 一个候选与它的概率。两个相近、难分的模型在累计分布里合成一个候选，model 写作 `<模型>|<模型>`。 */
export interface FingerprintCandidate {
  model: string
  display_name: string
  probability: number
}

/** 一份挑战的结果。part_started 事件里只有 index 与 challenge_id。 */
export interface FingerprintPart {
  index: number
  challenge_id: string
  status_code?: number
  error?: string
  /** 上游在这一份响应里回报的模型；缺省表示没观测到。 */
  reported_model?: string
  /** 从回答里拆出的题数。 */
  section_count?: number
  /** 这一份计入了归因。 */
  valid?: boolean
  invalid_reason?: string
  /** 这一份**自己**最像的候选；cumulative 是累计到这一份为止的分布（前几名）。 */
  attribution?: string
  cumulative?: FingerprintCandidate[]
  /** 累计分布落在难分的两个模型上之后，两者各自的概率。 */
  pair?: FingerprintCandidate[]
  latency_ms?: number
  output_tokens?: number
}

/** 执行结果：这次测试有没有跑完。 */
export type FingerprintExecution = 'completed' | 'cancelled' | 'failed'

/** 模型结论：跑出来的证据指向什么。只在执行完成时才有。 */
export type FingerprintVerdict = 'match' | 'mismatch' | 'inconclusive'

/** 整次测试的结论。 */
export interface FingerprintResult {
  execution: FingerprintExecution
  end_reason: string
  detail?: string
  verdict?: FingerprintVerdict
  /** 指纹结论指向的候选；分不清难分的两个模型时是合成的那个候选。 */
  decided?: string
  parts: number
  candidates?: FingerprintCandidate[]
  pair?: FingerprintCandidate[]
  /** 命中未发布家族时附带的家族成员与单次参考排名。 */
  family_members?: string[]
  family_ranking?: FingerprintCandidate[]
  family_note?: string
  /** 非空表示有证据没写进库：结论照常给出，但事后读库还原不全。 */
  persist_error?: string
}

export type FingerprintTestEvent =
  | { type: 'started'; test_id: string; target_model: string; max_parts: number }
  | { type: 'part_started'; test_id: string; part: FingerprintPart }
  | { type: 'part'; test_id: string; part: FingerprintPart }
  | { type: 'done'; test_id: string; result: FingerprintResult }
