package service

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

// 账号指纹测试的文本指纹库：每个模型在合并挑战每道题上的用词与词对计数，加上两层判定的参数。
// 由工作区的 sub2api-probe-lab/fingerprint/library.py build 生成，设计见 DESIGN-openai-fingerprint-test.md。
//
// 默认那份随二进制走；外部库放在 KONG_FINGERPRINT_BANK 所在的目录里，经管理接口换上、不重启（kong_fingerprint_bank_reload.go）。
// 换了库，同一份回答会算出不同结论，所以每一份探测记录都带着当时用的库版本。

//go:embed kong_data/gpt_text_bank.json
var kongFingerprintBankJSON []byte

const (
	kongTextBankSchema = "fp-lab-text-library"
	kongTextBankFormat = "packed"
	// kongTextMaxRoundsLimit 是库里最多份数的上限：每份都是这个账号上的一次真实请求。
	kongTextMaxRoundsLimit = 10
	// kongTextPairLogitLimit 是第二层各份截断后相加的上限，保证相加不溢出、sigmoid 不饱和成 0 或 1。
	kongTextPairLogitLimit = 700

	kongFingerprintFamilyPrefix     = "family:"
	kongFingerprintFamilyBetaMax    = 5.0
	kongFingerprintFamilyClipMax    = 20.0
	kongFingerprintFamilyBiasSumTol = 1e-6
)

// 允许小写字母、数字及 . _ -，禁止冒号与竖线（保留名 group 在解析时另行拦截）。
var kongFingerprintFamilyNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// KongFPUnreleasedFamily 是一个未发布模型家族的成员列表与家族内校准参数。
type KongFPUnreleasedFamily struct {
	Members []string           `json:"members"`
	Bias    map[string]float64 `json:"bias"`
	Beta    float64            `json:"beta"`
	Clip    float64            `json:"clip"`
}

type kongTextUnreleasedFamilyFile struct {
	Members []string            `json:"members"`
	Bias    map[string]*float64 `json:"bias"`
	Beta    *float64            `json:"beta"`
	Clip    *float64            `json:"clip"`
}

// kongTextFamilies 是评分用的特征族，顺序与库文件的 families 一致。
var kongTextFamilies = []string{"word", "bigram"}

// kongTextBigramFamily 是相邻词对在 kongTextFamilies 里的位置，novelty 只看这一族。
const kongTextBigramFamily = 1

// KongFingerprintChallenge 是一份挑战：题目全文与请求条件都来自指纹库，换题就是换库。
type KongFingerprintChallenge struct {
	ID     string
	Prompt string
	// Effort 是请求的推理强度，与建库时一致。
	Effort string
}

// kongTextBankFile 是库文件里参与评分与判定的字段。数值字段用指针：缺字段与 null 都解成 nil，
// 与合法的 0 区分开，加载时一律拒绝。
type kongTextBankFile struct {
	Schema  string   `json:"schema"`
	BuiltAt string   `json:"built_at"`
	Effort  string   `json:"effort"`
	Models  []string `json:"models"`
	// Unreleased 是库里还没发布、只有暂定名的模型（如 sol-1201），可选，缺失等于空列表。
	Unreleased []string `json:"unreleased"`
	// UnreleasedFamilies 是把相近未发布子版本归为同一家族的可选配置，缺失等于空对象。
	UnreleasedFamilies map[string]*kongTextUnreleasedFamilyFile `json:"unreleased_families"`
	Tasks              []string                                 `json:"tasks"`
	Families           []string                                 `json:"families"`
	Alpha              *float64                                 `json:"alpha"`
	Format             string                                   `json:"format"`
	InstructionsSHA256 string                                   `json:"instructions_sha256"`
	Challenge          *struct {
		ID       string   `json:"id"`
		Prompt   string   `json:"prompt"`
		Sections []string `json:"sections"`
	} `json:"challenge"`
	TwoLevel *struct {
		Group        []string `json:"group"`
		Tau          *float64 `json:"tau"`
		MaxRounds    *int     `json:"max_rounds"`
		PairMinParts *int     `json:"pair_min_parts"`
		Beta1        *float64 `json:"beta1"`
		Pair         *struct {
			W   *float64 `json:"w"`
			M   *float64 `json:"m"`
			Cap *float64 `json:"cap"`
		} `json:"pair"`
	} `json:"two_level"`
	// Counts 是 题 → 特征族 → 模型 → 特征 → 计数。
	Counts map[string]map[string]map[string]map[string]*float64 `json:"counts"`
}

// kongTextFamilyTable 是一道题、一个特征族预先算好的对数概率：已见特征为
// log((c + α) / (N + α·V))，未见特征为 log(α / (N + α·V))，按模型顺序排列。
type kongTextFamilyTable struct {
	logProb map[string][]float64
	unseen  []float64
}

// KongFingerprintBank 是加载并校验过的文本指纹库。
type KongFingerprintBank struct {
	// Models 是库里的候选模型；除未发布类以外都是可选的目标。
	Models    []string
	Challenge KongFingerprintChallenge
	// Group 是难分的一对：第一层把它们合并成一类，第二层再分。
	Group [2]string
	// unreleased 是未发布类，按库文件的顺序：照常参与评分与判定，但不能作目标，测出它时巡测归为疑似新模型。
	unreleased []string
	// unreleasedFamilies 是按家族名索引的未发布家族配置；familyNames 按字典序排列；familyByMember 是成员到家族名的反查。
	unreleasedFamilies map[string]KongFPUnreleasedFamily
	familyNames        []string
	familyByMember     map[string]string
	// sections 是合并挑战各题的名字，按题号排列；tables 与它对齐，每题按 kongTextFamilies 的顺序。
	sections []string
	tables   [][]kongTextFamilyTable

	tau, beta1            float64
	pairW, pairM, pairCap float64
	maxParts, pairMinPts  int

	builtAt string
	digest  string
	source  string
}

func kongTextPositive(v *float64) bool {
	return v != nil && *v > 0 && !math.IsInf(*v, 0)
}

func kongTextFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// kongParseFingerprintBank 解析并校验一份文本指纹库。
//
// 校验不是洁癖：计数缺了一个模型、题目对不上号时，评分照样会算出一个看起来正常的分数，而不是报错。
func kongParseFingerprintBank(data []byte, source string) (*KongFingerprintBank, error) {
	var file kongTextBankFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("解析指纹库(%s): %w", source, err)
	}
	fail := func(format string, args ...any) (*KongFingerprintBank, error) {
		return nil, fmt.Errorf("指纹库(%s)%s", source, fmt.Sprintf(format, args...))
	}
	if file.Schema != kongTextBankSchema {
		return fail("的 schema 是 %q，应为 %q", file.Schema, kongTextBankSchema)
	}
	if file.Format != kongTextBankFormat {
		return fail("的 format 是 %q，应为 %q", file.Format, kongTextBankFormat)
	}
	if strings.TrimSpace(file.Effort) == "" {
		return fail("缺少推理强度 effort")
	}
	// 建库时的 instructions 必须就是测试请求要带的这一份：instructions 不同，模型的写法就不同。
	sum := sha256.Sum256([]byte(kongFingerprintInstructions()))
	if file.InstructionsSHA256 != hex.EncodeToString(sum[:]) {
		return fail("的 instructions 摘要与网关的默认 instructions 不一致")
	}
	if strings.Join(file.Families, ",") != strings.Join(kongTextFamilies, ",") {
		return fail("的特征族是 %v，应为 %v", file.Families, kongTextFamilies)
	}
	if !kongTextPositive(file.Alpha) {
		return fail("的平滑系数 alpha 必须是有限正数")
	}
	alpha := *file.Alpha

	if len(file.Models) < 2 {
		return fail("至少要有两个模型")
	}
	modelSeen := make(map[string]bool, len(file.Models))
	for i, m := range file.Models {
		if strings.TrimSpace(m) == "" || m != strings.TrimSpace(m) {
			return fail("的第 %d 个模型名为空或带空白", i+1)
		}
		if m == "group" || strings.Contains(m, "|") || strings.HasPrefix(m, kongFingerprintFamilyPrefix) {
			return fail("的模型名 %q 与保留标识空间冲突", m)
		}
		if modelSeen[m] {
			return fail("的模型 %q 重复", m)
		}
		modelSeen[m] = true
	}

	ch := file.Challenge
	if ch == nil || strings.TrimSpace(ch.ID) == "" || strings.TrimSpace(ch.Prompt) == "" {
		return fail("缺少挑战的 id 或题目全文")
	}
	if len(ch.Sections) == 0 || len(ch.Sections) > 99 || len(ch.Sections) != len(file.Tasks) {
		return fail("的挑战有 %d 道题、tasks 有 %d 项，必须一致且不超过 99", len(ch.Sections), len(file.Tasks))
	}
	sectionSeen := make(map[string]bool, len(ch.Sections))
	for i, name := range ch.Sections {
		if name == "" || file.Tasks[i] != "pk-"+name {
			return fail("的第 %d 道题 %q 与 tasks 的 %q 对不上", i+1, name, file.Tasks[i])
		}
		// 题名重复时拆题只认第一次出现，评分却按题号逐个计入，同一道题会算两次、另一道题丢掉。
		if sectionSeen[name] {
			return fail("的题名 %q 重复", name)
		}
		sectionSeen[name] = true
	}

	tl := file.TwoLevel
	if tl == nil || tl.Pair == nil {
		return fail("缺少两层判定参数 two_level")
	}
	if len(tl.Group) != 2 || tl.Group[0] == tl.Group[1] || !modelSeen[tl.Group[0]] || !modelSeen[tl.Group[1]] {
		return fail("的 two_level.group 必须是库里两个不同的模型，实际 %v", tl.Group)
	}
	if tl.Tau == nil || !(*tl.Tau > 0.5 && *tl.Tau < 1) {
		return fail("的阈值 tau 必须在 (0.5, 1) 内")
	}
	if tl.MaxRounds == nil || tl.PairMinParts == nil || *tl.PairMinParts < 1 || *tl.MaxRounds < *tl.PairMinParts ||
		*tl.MaxRounds > kongTextMaxRoundsLimit {
		return fail("的份数参数必须满足 %d ≥ max_rounds ≥ pair_min_parts ≥ 1", kongTextMaxRoundsLimit)
	}
	if !kongTextPositive(tl.Beta1) || !kongTextPositive(tl.Pair.W) || !kongTextPositive(tl.Pair.Cap) {
		return fail("的 beta1、pair.w、pair.cap 必须是有限正数")
	}
	if *tl.Pair.Cap*float64(*tl.MaxRounds) > kongTextPairLogitLimit {
		return fail("的 pair.cap × max_rounds 不能超过 %d", kongTextPairLogitLimit)
	}
	if tl.Pair.M == nil || math.IsNaN(*tl.Pair.M) || math.IsInf(*tl.Pair.M, 0) {
		return fail("的 pair.m 必须是有限值")
	}
	// 未发布类不能在难分的一对里（第二层只分那两个已知模型），也不能是 luna 档（测出 luna 要归为降智，不是新模型）。
	unreleased := make([]string, 0, len(file.Unreleased))
	for _, m := range file.Unreleased {
		switch {
		case !modelSeen[m]:
			return fail("的未发布类 %q 不是库里的模型", m)
		case slices.Contains(unreleased, m):
			return fail("的未发布类 %q 重复", m)
		case m == tl.Group[0] || m == tl.Group[1]:
			return fail("的未发布类 %q 在难分的一对里", m)
		case kongGuardLunaModels[m]:
			return fail("的未发布类 %q 是 luna 档", m)
		}
		unreleased = append(unreleased, m)
	}
	// 巡测与哨兵都凭指纹认出降到 luna：少了 luna 档，降智会被归到别的模型上。
	for _, m := range kongFingerprintLunaModels() {
		if !modelSeen[m] {
			return fail("缺少 luna 档模型 %s", m)
		}
	}

	unreleasedSet := make(map[string]bool, len(unreleased))
	for _, m := range unreleased {
		unreleasedSet[m] = true
	}
	groupClass := tl.Group[0] + "|" + tl.Group[1]
	unreleasedFamilies := make(map[string]KongFPUnreleasedFamily, len(file.UnreleasedFamilies))
	familyNames := make([]string, 0, len(file.UnreleasedFamilies))
	familyByMember := make(map[string]string)
	for fname := range file.UnreleasedFamilies {
		familyNames = append(familyNames, fname)
	}
	sort.Strings(familyNames)
	for _, fname := range familyNames {
		if !kongFingerprintFamilyNameRe.MatchString(fname) || fname == "group" {
			return fail("的未发布家族名 %q 不合法", fname)
		}
		if modelSeen[fname] || fname == groupClass || modelSeen[kongFingerprintFamilyPrefix+fname] {
			return fail("的未发布家族名 %q 与现有模型或组合标识冲突", fname)
		}
		rawFam := file.UnreleasedFamilies[fname]
		if rawFam == nil {
			return fail("的未发布家族 %q 不能为空", fname)
		}
		if len(rawFam.Members) < 2 {
			return fail("的未发布家族 %q 至少需要 2 个成员", fname)
		}
		members := make([]string, 0, len(rawFam.Members))
		memberSet := make(map[string]bool, len(rawFam.Members))
		for _, m := range rawFam.Members {
			if !modelSeen[m] || !unreleasedSet[m] {
				return fail("的未发布家族 %q 成员 %q 必须同时属于 models 与 unreleased", fname, m)
			}
			if memberSet[m] {
				return fail("的未发布家族 %q 成员 %q 重复", fname, m)
			}
			if prevFam, dup := familyByMember[m]; dup {
				return fail("的未发布成员 %q 同时出现在家族 %q 与 %q 中", m, prevFam, fname)
			}
			memberSet[m] = true
			familyByMember[m] = fname
			members = append(members, m)
		}
		if len(rawFam.Bias) != len(members) {
			return fail("的未发布家族 %q 的 bias 键集合必须与 members 完全一致", fname)
		}
		bias := make(map[string]float64, len(members))
		var biasSum float64
		for _, m := range members {
			bp, ok := rawFam.Bias[m]
			if !ok || bp == nil || !kongTextFinite(*bp) {
				return fail("的未发布家族 %q 缺少或包含非法成员 %q 的 bias", fname, m)
			}
			bias[m] = *bp
			biasSum += *bp
		}
		if math.Abs(biasSum) > kongFingerprintFamilyBiasSumTol {
			return fail("的未发布家族 %q 的 bias 绝对和必须不超过 %.0e", fname, kongFingerprintFamilyBiasSumTol)
		}
		if rawFam.Beta == nil || !kongTextFinite(*rawFam.Beta) || *rawFam.Beta <= 0 || *rawFam.Beta > kongFingerprintFamilyBetaMax {
			return fail("的未发布家族 %q 的 beta 必须在 (0, %.1f] 内", fname, kongFingerprintFamilyBetaMax)
		}
		if rawFam.Clip == nil || !kongTextFinite(*rawFam.Clip) || *rawFam.Clip <= 0 || *rawFam.Clip > kongFingerprintFamilyClipMax {
			return fail("的未发布家族 %q 的 clip 必须在 (0, %.1f] 内", fname, kongFingerprintFamilyClipMax)
		}
		unreleasedFamilies[fname] = KongFPUnreleasedFamily{
			Members: members,
			Bias:    bias,
			Beta:    *rawFam.Beta,
			Clip:    *rawFam.Clip,
		}
	}

	bank := &KongFingerprintBank{
		Models:             file.Models,
		Challenge:          KongFingerprintChallenge{ID: ch.ID, Prompt: ch.Prompt, Effort: file.Effort},
		Group:              [2]string{tl.Group[0], tl.Group[1]},
		unreleased:         unreleased,
		unreleasedFamilies: unreleasedFamilies,
		familyNames:        familyNames,
		familyByMember:     familyByMember,
		sections:           ch.Sections,
		tables:             make([][]kongTextFamilyTable, len(file.Tasks)),
		tau:                *tl.Tau, beta1: *tl.Beta1,
		pairW: *tl.Pair.W, pairM: *tl.Pair.M, pairCap: *tl.Pair.Cap,
		maxParts: *tl.MaxRounds, pairMinPts: *tl.PairMinParts,
		builtAt: file.BuiltAt, source: source,
	}
	for ti, task := range file.Tasks {
		for _, family := range kongTextFamilies {
			byModel := file.Counts[task][family]
			if len(byModel) != len(file.Models) {
				return fail("的 %s/%s 计数有 %d 个模型，应为 %d", task, family, len(byModel), len(file.Models))
			}
			vocab := map[string]bool{}
			totals := make([]float64, len(file.Models))
			for mi, m := range file.Models {
				counts, ok := byModel[m]
				// 计数对象为 null 时键在、值是 nil map，遍历不报错，会被当成这个模型什么都没见过。
				if !ok || counts == nil {
					return fail("的 %s/%s 缺少模型 %s 的计数", task, family, m)
				}
				for feature, c := range counts {
					if c == nil || *c < 0 || *c != math.Trunc(*c) || math.IsInf(*c, 0) {
						return fail("的 %s/%s/%s 特征 %q 的计数必须是非负整数", task, family, m, feature)
					}
					vocab[feature] = true
					totals[mi] += *c
				}
			}
			// 词表大小是全部模型的并集再加 1，留给没见过的特征。
			size := float64(len(vocab) + 1)
			table := kongTextFamilyTable{logProb: make(map[string][]float64, len(vocab)), unseen: make([]float64, len(file.Models))}
			// 每个参数单独有限，算出来的对数概率仍可能溢出或下溢成无穷，之后的得分与概率会变成 NaN：
			// NaN 参与比较恒为假，判定会照常走下去给出错误结论，落库时编码也会失败。
			for mi, m := range file.Models {
				denom := totals[mi] + alpha*size
				table.unseen[mi] = math.Log(alpha / denom)
				if !kongTextFinite(table.unseen[mi]) {
					return fail("的 %s/%s/%s 计数或 alpha 取值使对数概率不是有限值", task, family, m)
				}
				for feature := range vocab {
					row := table.logProb[feature]
					if row == nil {
						row = make([]float64, len(file.Models))
						table.logProb[feature] = row
					}
					row[mi] = math.Log((kongTextCount(byModel[m], feature) + alpha) / denom)
					if !kongTextFinite(row[mi]) {
						return fail("的 %s/%s/%s 计数或 alpha 取值使对数概率不是有限值", task, family, m)
					}
				}
			}
			bank.tables[ti] = append(bank.tables[ti], table)
		}
	}
	if len(file.Counts) != len(file.Tasks) {
		return fail("的计数有 %d 道题，应为 %d", len(file.Counts), len(file.Tasks))
	}

	digest := sha256.Sum256(data)
	bank.digest = hex.EncodeToString(digest[:])
	return bank, nil
}

// kongFingerprintLunaModels 是 luna 档的模型（kongGuardLunaModels），按名字排序。
func kongFingerprintLunaModels() []string {
	out := make([]string, 0, len(kongGuardLunaModels))
	for m := range kongGuardLunaModels {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// kongFingerprintSameMethod 核对外部库与内置库的方法一致：挑战（标识、题名与顺序、题目全文）、推理强度、判定阈值、最多份数、
// 第二层最少份数与难分的一对（有序，第二层得分差的方向随它定）。instructions 摘要在解析时已与网关的默认 instructions 比过。
// 其余字段（计数、α、β1、w、m、cap、模型列表、样本量、建库时间与诊断统计）随样本变化，不比较。弹窗与设计文档按方法写成了
// 固定说明，改方法要随代码发布。
func kongFingerprintSameMethod(embedded, b *KongFingerprintBank) error {
	switch {
	case b.Challenge.ID != embedded.Challenge.ID:
		return fmt.Errorf("挑战标识是 %q，内置库是 %q", b.Challenge.ID, embedded.Challenge.ID)
	case !slices.Equal(b.sections, embedded.sections):
		return fmt.Errorf("题名与顺序是 %v，内置库是 %v", b.sections, embedded.sections)
	case b.Challenge.Prompt != embedded.Challenge.Prompt:
		return fmt.Errorf("题目全文与内置库不同")
	case b.Challenge.Effort != embedded.Challenge.Effort:
		return fmt.Errorf("推理强度是 %q，内置库是 %q", b.Challenge.Effort, embedded.Challenge.Effort)
	case b.tau != embedded.tau:
		return fmt.Errorf("阈值 tau 是 %v，内置库是 %v", b.tau, embedded.tau)
	case b.maxParts != embedded.maxParts:
		return fmt.Errorf("最多份数是 %d，内置库是 %d", b.maxParts, embedded.maxParts)
	case b.pairMinPts != embedded.pairMinPts:
		return fmt.Errorf("第二层最少份数是 %d，内置库是 %d", b.pairMinPts, embedded.pairMinPts)
	case b.Group != embedded.Group:
		return fmt.Errorf("难分的一对是 %v，内置库是 %v（有序）", b.Group, embedded.Group)
	}
	return nil
}

// kongFingerprintInstructions 是挑战请求带的 instructions：网关的默认 instructions，换行统一为 LF。
// 嵌入的 instructions.txt 在 Windows 工作区会被检出成 CRLF；统一之后各平台构建发出的内容相同，也与建库时发送的相同。
func kongFingerprintInstructions() string {
	return strings.ReplaceAll(openai.DefaultInstructions, "\r\n", "\n")
}

func kongTextCount(counts map[string]*float64, feature string) float64 {
	if c := counts[feature]; c != nil {
		return *c
	}
	return 0
}

// MaxParts 是一次测试最多发几份挑战。
func (b *KongFingerprintBank) MaxParts() int {
	return b.maxParts
}

// GroupClass 是第一层里难分的一对合并成的那一类的标识。
func (b *KongFingerprintBank) GroupClass() string {
	return b.Group[0] + "|" + b.Group[1]
}

// FamilyClass 是第一层里一个未发布家族的候选标识（family:<家族名>）。
func (b *KongFingerprintBank) FamilyClass(name string) string {
	return kongFingerprintFamilyPrefix + name
}

// ParseFamilyClass 判断候选标识是不是当前库中的一个未发布家族，返回家族名。
func (b *KongFingerprintBank) ParseFamilyClass(id string) (string, bool) {
	if b == nil || !strings.HasPrefix(id, kongFingerprintFamilyPrefix) {
		return "", false
	}
	name := strings.TrimPrefix(id, kongFingerprintFamilyPrefix)
	if _, ok := b.unreleasedFamilies[name]; !ok {
		return "", false
	}
	return name, true
}

// UnreleasedFamily 返回指定未发布家族的配置。
func (b *KongFingerprintBank) UnreleasedFamily(name string) (KongFPUnreleasedFamily, bool) {
	if b == nil {
		return KongFPUnreleasedFamily{}, false
	}
	f, ok := b.unreleasedFamilies[name]
	return f, ok
}

// FamilyOfMember 返回成员所属的未发布家族名；不属于任何家族返回空串。
func (b *KongFingerprintBank) FamilyOfMember(member string) string {
	if b == nil {
		return ""
	}
	return b.familyByMember[member]
}

// UnreleasedFamiliesSummary 返回 家族名 -> 成员列表 的副本；无家族时返回 nil。
func (b *KongFingerprintBank) UnreleasedFamiliesSummary() map[string][]string {
	if b == nil || len(b.unreleasedFamilies) == 0 {
		return nil
	}
	out := make(map[string][]string, len(b.unreleasedFamilies))
	for _, fname := range b.familyNames {
		out[fname] = append([]string(nil), b.unreleasedFamilies[fname].Members...)
	}
	return out
}

// DisplayName 返回候选的展示名：模型就是模型 id，合并的那一类列出两个模型，未发布家族列出家族名与成员。
func (b *KongFingerprintBank) DisplayName(id string) string {
	if id == b.GroupClass() {
		return b.Group[0] + " / " + b.Group[1]
	}
	if fname, ok := b.ParseFamilyClass(id); ok {
		return fmt.Sprintf("未发布家族 %s（%s）", fname, strings.Join(b.unreleasedFamilies[fname].Members, " / "))
	}
	return id
}

// HasModel 报告该模型是否在库里。闭集归因下库外模型会被归到最像的候选，所以目标必须在库里。
func (b *KongFingerprintBank) HasModel(id string) bool {
	return slices.Contains(b.Models, id)
}

// IsUnreleased 报告该模型是不是库里的未发布类。
func (b *KongFingerprintBank) IsUnreleased(id string) bool {
	return slices.Contains(b.unreleased, id)
}

// CanTarget 报告该模型能否作测试目标：在库里，且不是未发布类（暂定名是我们起的，上游不认这个名字）。
func (b *KongFingerprintBank) CanTarget(id string) bool {
	return b.HasModel(id) && !b.IsUnreleased(id)
}

// Unreleased 是库里的未发布类，按库文件的顺序；没有时是空列表。
func (b *KongFingerprintBank) Unreleased() []string {
	return b.unreleased
}

// Digest 是库文件原文的 sha256。
func (b *KongFingerprintBank) Digest() string {
	return b.digest
}

// Version 是写进每一份探测记录的库标识。换了库或判定规则，同一份回答会得出不同结论，
// 没有版本标识就既不能复核也不能重算。
func (b *KongFingerprintBank) Version() map[string]any {
	v := map[string]any{
		"schema":       kongTextBankSchema,
		"built_at":     b.builtAt,
		"digest":       b.digest,
		"source":       b.source,
		"challenge":    b.Challenge.ID,
		"rule_version": kongFingerprintRuleVersion,
		"unreleased":   b.unreleased,
	}
	if fams := b.UnreleasedFamiliesSummary(); len(fams) > 0 {
		v["unreleased_families"] = fams
	}
	return v
}

// KongFPBankInfo 是换库接口与状态里的一份库。
type KongFPBankInfo struct {
	Digest  string `json:"digest"`
	BuiltAt string `json:"built_at"`
	// Source 是 embedded（内置库）或 file:<现行库文件>。
	Source             string              `json:"source"`
	Models             []string            `json:"models"`
	Unreleased         []string            `json:"unreleased"`
	UnreleasedFamilies map[string][]string `json:"unreleased_families,omitempty"`
	BaselineSeq        int64               `json:"baseline_seq,omitempty"`
}

// Info 是这份库的版本、来源、模型列表、未发布类与未发布家族摘要。
func (b *KongFingerprintBank) Info() KongFPBankInfo {
	return KongFPBankInfo{
		Digest:             b.digest,
		BuiltAt:            b.builtAt,
		Source:             b.source,
		Models:             b.Models,
		Unreleased:         b.unreleased,
		UnreleasedFamilies: b.UnreleasedFamiliesSummary(),
	}
}
