package service

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// 文本指纹的评分与两层判定。与 sub2api-probe-lab/fingerprint/library.py 的 split_packed / score / decide 逐条对应，
// testdata/kong_fingerprint_text_golden.json 锁住两边算出的结果一致。

// kongTextHeaderRe 是合并回答里每道题开头的 "### N" 行。题号只认 ASCII 数字。
var kongTextHeaderRe = regexp.MustCompile(`(?m)^[ \t]*#{2,4}[ \t]*([0-9]{1,2})[ \t]*\.?[ \t]*$`)

var kongTextWordRe = regexp.MustCompile(`[a-z']+`)

// kongTextSplit 按 "### N" 行把合并回答拆成 {题名: 该题回答}。题号超出范围的行只当分隔，
// 同一题号重复出现时只取第一次；拆不出的题不出现在结果里。
func kongTextSplit(text string, sections []string) map[string]string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	marks := kongTextHeaderRe.FindAllStringSubmatchIndex(text, -1)
	out := make(map[string]string)
	for i, mark := range marks {
		number, err := strconv.Atoi(text[mark[2]:mark[3]])
		if err != nil || number < 1 || number > len(sections) {
			continue
		}
		name := sections[number-1]
		if _, seen := out[name]; seen {
			continue
		}
		end := len(text)
		if i+1 < len(marks) {
			end = marks[i+1][0]
		}
		out[name] = strings.TrimSpace(text[mark[1]:end])
	}
	return out
}

// kongTextCounter 是按首次出现顺序记录的特征计数。
type kongTextCounter struct {
	keys   []string
	counts map[string]int
	total  int
}

func (c *kongTextCounter) add(key string) {
	if c.counts == nil {
		c.counts = make(map[string]int)
	}
	if _, ok := c.counts[key]; !ok {
		c.keys = append(c.keys, key)
	}
	c.counts[key]++
	c.total++
}

// kongTextFeatures 取一段回答的用词与相邻词对，顺序与 kongTextFamilies 一致。
//
// 小写化与 Python 的 str.lower 对齐：U+0130（带点大写 I）在 Python 里变成 "i" 加组合点，
// Go 的 ToLower 只给 "i"，两边切出的词会不同。
func kongTextFeatures(text string) [2]kongTextCounter {
	lower := strings.ToLower(strings.ReplaceAll(text, "İ", "i̇"))
	words := kongTextWordRe.FindAllString(lower, -1)
	var out [2]kongTextCounter
	for i, w := range words {
		out[0].add(w)
		if i > 0 {
			out[1].add(words[i-1] + " " + w)
		}
	}
	return out
}

// scoreSection 给一道题的回答对每个模型打分：每个特征族的对数似然按特征总数平均后相加。
func (b *KongFingerprintBank) scoreSection(task int, body string) []float64 {
	out := make([]float64, len(b.Models))
	for f, counter := range kongTextFeatures(body) {
		if counter.total == 0 {
			continue
		}
		table := b.tables[task][f]
		for mi := range out {
			var sum float64
			for _, key := range counter.keys {
				lp := table.unseen[mi]
				if row, ok := table.logProb[key]; ok {
					lp = row[mi]
				}
				sum += float64(counter.counts[key]) * lp
			}
			out[mi] += sum / float64(counter.total)
		}
	}
	return out
}

// kongTextPartScore 是一份合并回答的评分。
type kongTextPartScore struct {
	// SectionCount 是拆出的题数。
	SectionCount int
	// Sections 是 题名 → 模型 → 得分，只含拆出的题。
	Sections map[string]map[string]float64
	// Scores 是各题之和，模型 → 得分。
	Scores map[string]float64
}

// ScoreAnswer 拆分一份合并回答并打分。
func (b *KongFingerprintBank) ScoreAnswer(text string) kongTextPartScore {
	split := kongTextSplit(text, b.sections)
	out := kongTextPartScore{
		SectionCount: len(split),
		Sections:     make(map[string]map[string]float64, len(split)),
		Scores:       make(map[string]float64, len(b.Models)),
	}
	for _, m := range b.Models {
		out.Scores[m] = 0
	}
	for ti, name := range b.sections {
		body, ok := split[name]
		if !ok {
			continue
		}
		scores := b.scoreSection(ti, body)
		section := make(map[string]float64, len(b.Models))
		for mi, m := range b.Models {
			section[m] = scores[mi]
			out.Scores[m] += scores[mi]
		}
		out.Sections[name] = section
	}
	return out
}

// Novelty 是一份合并回答不像库内任何模型的程度（与 sub2api-probe-lab/fingerprint/ood.py 的 measure 一致）：每道题的相邻词对里，
// 库内所有模型在这道题上都没写过的比例，各题等权平均。分词只认直撇号，同一句话用直撇号或弯撇号会切出不同的词对，所以把撇号
// 统一成两种写法各算一遍、取较小者。拆不出题或没有词对时 ok 为 false。
func (b *KongFingerprintBank) Novelty(text string) (value float64, ok bool) {
	for _, variant := range []string{strings.ReplaceAll(text, "'", "’"), strings.ReplaceAll(text, "’", "'")} {
		if v, has := b.noveltyOf(variant); has && (!ok || v < value) {
			value, ok = v, true
		}
	}
	return value, ok
}

func (b *KongFingerprintBank) noveltyOf(text string) (float64, bool) {
	split := kongTextSplit(text, b.sections)
	var sum float64
	n := 0
	for ti, name := range b.sections {
		body, has := split[name]
		if !has {
			continue
		}
		bigrams := kongTextFeatures(body)[kongTextBigramFamily]
		if bigrams.total == 0 {
			continue
		}
		vocab := b.tables[ti][kongTextBigramFamily].logProb
		unseen := 0
		for _, key := range bigrams.keys {
			if _, seen := vocab[key]; !seen {
				unseen += bigrams.counts[key]
			}
		}
		sum += float64(unseen) / float64(bigrams.total)
		n++
	}
	if n == 0 {
		return 0, false
	}
	return sum / float64(n), true
}

// kongTextClassProb 是第一层的一类与它的概率。
type kongTextClassProb struct {
	Class       string
	Probability float64
}

// level1 是第一层：对全部具体模型做 softmax(β1 × 得分)，难分的一对合并成一类，每个未发布家族按互斥成员概率求和合并成 family:<F>。
// 顺序固定为：独立模型按库中顺序在前、难分一对随后、未发布家族按家族名字典序在最后，并列时取靠前的。
func (b *KongFingerprintBank) level1(scores map[string]float64) []kongTextClassProb {
	top := math.Inf(-1)
	for _, m := range b.Models {
		top = math.Max(top, scores[m])
	}
	weights := make([]float64, len(b.Models))
	var total float64
	for i, m := range b.Models {
		weights[i] = math.Exp(b.beta1 * (scores[m] - top))
		total += weights[i]
	}
	out := make([]kongTextClassProb, 0, len(b.Models)+1)
	var group float64
	var famSums map[string]float64
	if len(b.familyNames) > 0 {
		famSums = make(map[string]float64, len(b.familyNames))
	}
	for i, m := range b.Models {
		p := weights[i] / total
		if m == b.Group[0] || m == b.Group[1] {
			group += p
			continue
		}
		if fname, ok := b.familyByMember[m]; ok {
			famSums[fname] += p
			continue
		}
		out = append(out, kongTextClassProb{Class: m, Probability: p})
	}
	out = append(out, kongTextClassProb{Class: b.GroupClass(), Probability: group})
	for _, fname := range b.familyNames {
		out = append(out, kongTextClassProb{Class: b.FamilyClass(fname), Probability: famSums[fname]})
	}
	return out
}

// Level1Probs 返回一份得分的第一层分布（包含难分一对与各未发布家族）。
func (b *KongFingerprintBank) Level1Probs(scores map[string]float64) []kongTextClassProb {
	return b.level1(scores)
}

// PartFeatureStats 统计一份合并回答中有至少 1 个合法词特征的题数与全篇合法词特征总数。
func (b *KongFingerprintBank) PartFeatureStats(text string) (nonEmptySections int, totalWords int) {
	split := kongTextSplit(text, b.sections)
	for _, name := range b.sections {
		body, ok := split[name]
		if !ok {
			continue
		}
		words := kongTextFeatures(body)[0].total
		if words > 0 {
			nonEmptySections++
			totalWords += words
		}
	}
	return nonEmptySections, totalWords
}

// FamilyDelta 计算一份得分在指定未发布家族内的居中去偏截断差分向量 Δ^(i)。
func (b *KongFingerprintBank) FamilyDelta(family string, scores map[string]float64) (map[string]float64, bool) {
	cfg, ok := b.unreleasedFamilies[family]
	if !ok || len(cfg.Members) < 2 || len(scores) == 0 {
		return nil, false
	}
	raw := make(map[string]float64, len(cfg.Members))
	var sum float64
	for _, m := range cfg.Members {
		s, has := scores[m]
		if !has || !kongTextFinite(s) {
			return nil, false
		}
		r := s + cfg.Bias[m]
		raw[m] = r
		sum += r
	}
	mean := sum / float64(len(cfg.Members))
	out := make(map[string]float64, len(cfg.Members))
	for _, m := range cfg.Members {
		d := raw[m] - mean
		if d > cfg.Clip {
			d = cfg.Clip
		} else if d < -cfg.Clip {
			d = -cfg.Clip
		}
		out[m] = d
	}
	return out, true
}

const (
	kongFPMSubversionWindowSize = 10
	kongFPMSubversionMinParts   = 6
	kongFPMSubversionTau        = 0.95
	kongFPMSubversionMaxAge     = 24 * 60 * 60 // 秒（24 小时）
	kongFPMSubversionMinSect    = 7
	kongFPMSubversionMinWords   = 50
	kongFPMSubversionMinL1Prob  = 0.95
)

// FamilyWindowState 对同一家族的多份得分做纯无状态滑窗聚合，返回状态（collecting / confirmed / ambiguous）、
// 确认成员（非 confirmed 时为空）及成员相对支持度分布。并列按成员名字典序裁决。
func (b *KongFingerprintBank) FamilyWindowState(family string, parts []map[string]float64) (state, member string, support map[string]float64, ok bool) {
	cfg, exists := b.unreleasedFamilies[family]
	if !exists || len(cfg.Members) < 2 {
		return "", "", nil, false
	}
	if len(parts) == 0 {
		return "collecting", "", nil, true
	}
	z := make(map[string]float64, len(cfg.Members))
	for _, p := range parts {
		d, valid := b.FamilyDelta(family, p)
		if !valid {
			return "", "", nil, false
		}
		for _, m := range cfg.Members {
			z[m] += d[m]
		}
	}
	top := math.Inf(-1)
	for _, m := range cfg.Members {
		if z[m] > top {
			top = z[m]
		}
	}
	weights := make(map[string]float64, len(cfg.Members))
	var total float64
	for _, m := range cfg.Members {
		w := math.Exp(cfg.Beta * (z[m] - top))
		weights[m] = w
		total += w
	}
	if total <= 0 || !kongTextFinite(total) {
		return "", "", nil, false
	}
	support = make(map[string]float64, len(cfg.Members))
	sortedMembers := append([]string(nil), cfg.Members...)
	sort.Strings(sortedMembers)
	bestM := sortedMembers[0]
	bestP := -1.0
	for _, m := range sortedMembers {
		p := weights[m] / total
		support[m] = p
		if p > bestP {
			bestP = p
			bestM = m
		}
	}
	switch {
	case len(parts) < kongFPMSubversionMinParts:
		return "collecting", "", support, true
	case bestP >= kongFPMSubversionTau:
		return "confirmed", bestM, support, true
	default:
		return "ambiguous", "", support, true
	}
}

// FamilySinglePartRanking 为人工测试生成本次有效份在家族内的校准支持度排名（仅供参考）。
func (b *KongFingerprintBank) FamilySinglePartRanking(family string, parts []map[string]float64) []KongFingerprintCandidateView {
	_, _, support, ok := b.FamilyWindowState(family, parts)
	if !ok || len(support) == 0 {
		return nil
	}
	out := make([]KongFingerprintCandidateView, 0, len(support))
	for m, p := range support {
		out = append(out, KongFingerprintCandidateView{Model: m, DisplayName: b.DisplayName(m), Probability: p})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Probability != out[j].Probability {
			return out[i].Probability > out[j].Probability
		}
		return out[i].Model < out[j].Model
	})
	return out
}

func kongTextTop(classes []kongTextClassProb) kongTextClassProb {
	best := classes[0]
	for _, c := range classes[1:] {
		if c.Probability > best.Probability {
			best = c
		}
	}
	return best
}

// PartAttribution 是一份回答自己在第一层最像的那一类。
func (b *KongFingerprintBank) PartAttribution(scores map[string]float64) string {
	return kongTextTop(b.level1(scores)).Class
}

// pairProb 是第二层：每份的得分差按等方差正态换算成对数几率并截到 ±cap，各份相加后取 sigmoid，
// 给出这一对里第一个模型的概率。
func (b *KongFingerprintBank) pairProb(parts []map[string]float64) float64 {
	var z float64
	for _, part := range parts {
		logit := b.pairW * (part[b.Group[0]] - part[b.Group[1]] - b.pairM)
		z += math.Max(math.Min(logit, b.pairCap), -b.pairCap)
	}
	z = math.Max(math.Min(z, 700), -700)
	return 1 / (1 + math.Exp(-z))
}

// kongTextDecision 是一份挑战之后的判定状态。
type kongTextDecision struct {
	// Verdict 为空表示还不能下结论，继续发下一份。
	Verdict string
	Reason  string
	// Decided 是结论指向的模型；第二层分不清时是合并的那一类。
	Decided string
	// Level1 是累计得分的第一层分布；没有有效份时为空。
	Level1 []kongTextClassProb
	// Pair 是第二层这一对各自的概率，按 Group 的顺序；没进入第二层时为空。
	Pair []kongTextClassProb
}

// Decide 按两层判定规则给出第 rounds 份之后的状态。parts 是各份有效回答的得分，rounds 是已用掉的份数
// （含无效份）。规则见 DESIGN-openai-fingerprint-test.md。
func (b *KongFingerprintBank) Decide(parts []map[string]float64, rounds int, target string) kongTextDecision {
	last := rounds >= b.maxParts
	var d kongTextDecision
	exhausted := func() kongTextDecision {
		if last {
			d.Verdict, d.Reason = KongFingerprintVerdictInconclusive, kongFingerprintEndPartsExhausted
		}
		return d
	}
	if len(parts) == 0 {
		return exhausted()
	}
	cumulative := make(map[string]float64, len(b.Models))
	for _, m := range b.Models {
		for _, part := range parts {
			cumulative[m] += part[m]
		}
	}
	d.Level1 = b.level1(cumulative)
	top := kongTextTop(d.Level1)
	// 写成取反：概率为 NaN 时也按不够把握处理。
	if !(top.Probability >= b.tau) {
		return exhausted()
	}
	// 不带票的各份请求不保证路由到同一个模型：各份第一层指向不同时只报告观察到了差异。
	for _, part := range parts {
		if b.PartAttribution(part) != top.Class {
			d.Verdict, d.Reason = KongFingerprintVerdictInconclusive, kongFingerprintEndPartsDisagree
			return d
		}
	}
	verdictFor := func(decided string) string {
		if decided == target {
			return KongFingerprintVerdictMatch
		}
		return KongFingerprintVerdictMismatch
	}
	if top.Class != b.GroupClass() {
		d.Verdict, d.Reason, d.Decided = verdictFor(top.Class), kongFingerprintEndConfident, top.Class
		return d
	}
	p := b.pairProb(parts)
	d.Pair = []kongTextClassProb{{Class: b.Group[0], Probability: p}, {Class: b.Group[1], Probability: 1 - p}}
	best := b.Group[1]
	if p >= 0.5 {
		best = b.Group[0]
	}
	switch {
	case target != b.Group[0] && target != b.Group[1]:
		d.Verdict, d.Reason, d.Decided = KongFingerprintVerdictMismatch, kongFingerprintEndConfident, best
	case len(parts) >= b.pairMinPts && math.Max(p, 1-p) >= b.tau:
		d.Verdict, d.Reason, d.Decided = verdictFor(best), kongFingerprintEndConfident, best
	case last:
		d.Verdict, d.Reason, d.Decided = KongFingerprintVerdictInconclusive, kongFingerprintEndPairUnresolved, b.GroupClass()
	}
	return d
}
