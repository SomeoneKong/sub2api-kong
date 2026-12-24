package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 指纹库句柄与换库（设计见 DESIGN-openai-fingerprint-test.md §3）：测试器、巡测与哨兵共用一个句柄，现行库随换库原子替换，
// 一次测试在开测时取一份、全程用它。外部库目录里三个文件各有一种身份：
//
//   - bank.next.json：候选，运维放上来、还没批准的库（写临时名再改名）；
//   - bank.json：现行，最近一次批准的外部库，启动时只读它；只有网关能让一份库成为现行；
//   - bank.prev.json：上一版，最近一次被换下的、曾经生效的外部库，回滚用。
//
// 批准点只有一个：改名覆盖或删除 bank.json。校验失败时文件与现行库都不变；批准前的文件操作失败时现行库不变（上一版可能已经
// 写下）。批准之后才换内存里的现行库，两步之间进程退出，重启读到的就是刚批准的库。巡测与哨兵不随换库启停，它们在每个动作点
// 按现行库判断能不能做（见各自的设计）。

// KongFingerprintBankPathEnv 指向外部库目录里的现行库 bank.json（如 /app/data/fingerprint/bank.json），目录就是它所在的目录。
// 没设时只用内置库。
const KongFingerprintBankPathEnv = "KONG_FINGERPRINT_BANK"

const (
	kongFPBankCurrentName = "bank.json"
	kongFPBankNextName    = "bank.next.json"
	kongFPBankPrevName    = "bank.prev.json"
	// kongFPBankMaxBytes 是库文件的上限（现行库约 0.7 MB），超过的算库本身无效。
	kongFPBankMaxBytes = 16 << 20
)

// 换库的来源。
const (
	KongFPBankSourceCandidate = "candidate"
	KongFPBankSourcePrev      = "prev"
	KongFPBankSourceEmbedded  = "embedded"
)

// 换库的结果。
const (
	KongFPBankApproved    = "approved"
	KongFPBankUnchanged   = "unchanged"
	KongFPBankNoCandidate = "no_candidate"
)

var (
	ErrKongFPBankSource        = errors.New("source 只能是 candidate、prev 或 embedded")
	ErrKongFPBankNotConfigured = errors.New("未配置外部库（没设 KONG_FINGERPRINT_BANK）")
	ErrKongFPBankBadConfig     = errors.New("外部库配置错误")
	ErrKongFPBankNoPrev        = errors.New("没有上一版（bank.prev.json 不存在）")
	errKongFPBankTooLarge      = errors.New("库文件超过上限")
)

// KongFPBankInvalidError 是库本身无效（解析或校验不过、超过大小上限）：文件与现行库都没变。
type KongFPBankInvalidError struct{ Err error }

func (e *KongFPBankInvalidError) Error() string { return e.Err.Error() }
func (e *KongFPBankInvalidError) Unwrap() error { return e.Err }

// KongFPBankReloadResult 是一次换库的结果。
type KongFPBankReloadResult struct {
	Source string `json:"source"`
	// Outcome 是 approved（换上了）、unchanged（目标与现行库摘要相同）或 no_candidate（目录里没有候选）。
	Outcome string         `json:"outcome"`
	Before  KongFPBankInfo `json:"before"`
	After   KongFPBankInfo `json:"after"`
	// BaselineSeq 是有效基线迁移的全局单调世代号。
	BaselineSeq int64 `json:"baseline_seq,omitempty"`
	// Consumers 是巡测与哨兵相对换后现行库的状态：不兼容的写明缺什么。
	Consumers map[string]KongFPConsumerStatus `json:"consumers"`
}

// KongFPBankReload 是最近一次换库的记录。
type KongFPBankReload struct {
	At      time.Time `json:"at"`
	Source  string    `json:"source"`
	Outcome string    `json:"outcome,omitempty"`
	// Error 非空表示这次没换成，现行库不变。
	Error string `json:"error,omitempty"`
	// Digest 是这次之后现行库的摘要。
	Digest string `json:"digest,omitempty"`
}

// KongFPBankFile 是外部库目录里一个文件的摘要（原文的 sha256）；读不了时记错误。
type KongFPBankFile struct {
	Digest string `json:"digest,omitempty"`
	Error  string `json:"error,omitempty"`
}

// KongFPBankStatus 是指纹库的状态（巡测状态接口里的 library 一块）。
type KongFPBankStatus struct {
	Current KongFPBankInfo `json:"current"`
	// Dir 是外部库目录；没设 KONG_FINGERPRINT_BANK 或配置错误时为空。
	Dir string `json:"dir,omitempty"`
	// Candidate、Prev 是目录里的候选与上一版；文件不存在时为空。
	Candidate  *KongFPBankFile   `json:"candidate,omitempty"`
	Prev       *KongFPBankFile   `json:"prev,omitempty"`
	LastReload *KongFPBankReload `json:"last_reload,omitempty"`
	// StartupError 是启动时没用外部库的原因：KONG_FINGERPRINT_BANK 配置错误，或现行库文件被拒（那时改用了内置库）。
	StartupError string                          `json:"startup_error,omitempty"`
	BaselineSeq  int64                           `json:"baseline_seq,omitempty"`
	Consumers    map[string]KongFPConsumerStatus `json:"consumers"`
}

// 用指纹库的两个消费者。
const (
	KongFPConsumerMonitor = "monitor"
	KongFPConsumerGuard   = "guard"
)

var kongFPConsumerNames = []string{KongFPConsumerMonitor, KongFPConsumerGuard}

// 消费者相对现行库的状态。
const (
	KongFPConsumerRunning  = "running"
	KongFPConsumerWaiting  = "waiting"
	KongFPConsumerDisabled = "disabled"
)

// KongFPConsumerStatus 是巡测或哨兵相对现行库的状态。
type KongFPConsumerStatus struct {
	// State 是 running（运行中，现行库兼容）、waiting（在运行，但现行库不兼容，相应的动作暂停，等兼容的库）或
	// disabled（未启用：配置无效或明确关闭）。
	State string `json:"state"`
	// Reason 是等待的原因（库里缺什么）。
	Reason string `json:"reason,omitempty"`
}

// kongFPConsumerState 按兼容检查的结果给出状态。
func kongFPConsumerState(err error) KongFPConsumerStatus {
	if err != nil {
		return KongFPConsumerStatus{State: KongFPConsumerWaiting, Reason: err.Error()}
	}
	return KongFPConsumerStatus{State: KongFPConsumerRunning}
}

// KongFingerprintBanks 是指纹库句柄。
type KongFingerprintBanks struct {
	embedded     *KongFingerprintBank
	embeddedJSON []byte
	// path 是现行库文件，dir 是它所在的目录；没设环境变量或配置错误时都为空。
	path, dir string
	// configErr 是 KONG_FINGERPRINT_BANK 的配置错误：这时只用内置库，候选与回滚返回这个原因。
	configErr error
	cur       atomic.Pointer[KongFingerprintBank]
	rename    func(oldpath, newpath string) error

	// mu 让换库一次只做一个，并保护 raw 与 fromFile。
	mu sync.Mutex
	// raw 是现行库的原文；fromFile 表示现行库来自 bank.json，只有这时换下的那份才写进 bank.prev.json。
	raw      []byte
	fromFile bool

	startupErr string
	// stMu 保护 last 与 checks（巡测、哨兵启动时登记，不等换库）。
	stMu sync.Mutex
	last *KongFPBankReload
	// checks 是运行中的巡测、哨兵与库的兼容检查，按消费者名；没有的是未启用。
	checks map[string]func(*KongFingerprintBank) error
	// onApproved 在换库文件提交成功后、发布新库指针时回调巡测：由巡测在 m.mu 内同步执行 publish 与递增 baseline_seq，
	// 保证新库指针发布与正在提交的旧基线批次严格串行，同时避免锁顺序反转。
	onApproved  func(bank *KongFingerprintBank, publish func(seq int64)) int64
	baselineSeq func() int64
	syncedSeq   atomic.Int64
}

// KongFingerprintBanksFromEnv 建指纹库句柄。内置库解析失败时返回错误（指纹测试整体不可用）。
func KongFingerprintBanksFromEnv() (*KongFingerprintBanks, error) {
	return newKongFingerprintBanks(kongFingerprintBankJSON, strings.TrimSpace(os.Getenv(KongFingerprintBankPathEnv)))
}

// newKongFingerprintBanks 按启动规则选库：没设外部库、或设了但 bank.json 不存在（显式回到内置之后就是这样）用内置库；
// bank.json 通过校验就用它；校验不过（磁盘损坏或有人手工改过）也用内置库，错误记进状态与日志——指纹测试是辅助功能，
// 坏文件不应让它整体不可用，用的是哪份库，状态和每份记录里都看得到。KONG_FINGERPRINT_BANK 的文件名不是 bank.json 时
// 按配置错误处理：只用内置库、不碰目录（否则现行库可能与候选或上一版是同一个文件）。
func newKongFingerprintBanks(embeddedJSON []byte, path string) (*KongFingerprintBanks, error) {
	embedded, err := kongParseFingerprintBank(embeddedJSON, "embedded")
	if err != nil {
		return nil, err
	}
	h := &KongFingerprintBanks{embedded: embedded, embeddedJSON: embeddedJSON, raw: embeddedJSON, rename: os.Rename,
		checks: map[string]func(*KongFingerprintBank) error{}}
	h.syncedSeq.Store(1)
	h.cur.Store(embedded)
	if path == "" {
		return h, nil
	}
	// 路径来自服务端环境变量，由运维自己设置，不是请求可控的输入。Clean 只为规范化。
	path = filepath.Clean(path)
	if filepath.Base(path) != kongFPBankCurrentName {
		h.configErr = fmt.Errorf("%w：%s=%s 的文件名必须是 %s", ErrKongFPBankBadConfig, KongFingerprintBankPathEnv, path, kongFPBankCurrentName)
		h.startupErr = h.configErr.Error()
		slog.Error("kong fingerprint: 外部指纹库配置错误，只用内置库", "error", h.configErr)
		return h, nil
	}
	h.path, h.dir = path, filepath.Dir(path)
	data, err := kongReadBankFile(h.path)
	if errors.Is(err, fs.ErrNotExist) {
		return h, nil
	}
	if err == nil {
		var bank *KongFingerprintBank
		if bank, err = h.parseExternal(data, "file:"+h.path); err == nil {
			h.cur.Store(bank)
			h.raw, h.fromFile = data, true
			return h, nil
		}
	}
	h.startupErr = err.Error()
	slog.Error("kong fingerprint: 现行外部指纹库不可用，改用内置库", "path", h.path, "error", err)
	return h, nil
}

// Current 是现行库。一次测试在开测时取一份，之后换库不影响它。
func (h *KongFingerprintBanks) Current() *KongFingerprintBank {
	return h.cur.Load()
}

// parseExternal 解析并校验一份外部库：现有的加载校验全部照旧，另外方法要与内置库一致。
func (h *KongFingerprintBanks) parseExternal(data []byte, source string) (*KongFingerprintBank, error) {
	bank, err := kongParseFingerprintBank(data, source)
	if err != nil {
		return nil, err
	}
	if err := kongFingerprintSameMethod(h.embedded, bank); err != nil {
		return nil, fmt.Errorf("指纹库(%s)与内置库的方法不一致：%w；改方法要随代码发布", source, err)
	}
	return bank, nil
}

// readExternal 读取并校验目录里的一份外部库；文件不存在时原样返回 fs.ErrNotExist，库本身无效（超过上限、解析或校验不过）
// 时返回 KongFPBankInvalidError。
func (h *KongFingerprintBanks) readExternal(path, what string) ([]byte, *KongFingerprintBank, error) {
	data, err := kongReadBankFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil, err
	case errors.Is(err, errKongFPBankTooLarge):
		return nil, nil, &KongFPBankInvalidError{Err: err}
	case err != nil:
		return nil, nil, fmt.Errorf("读%s: %w", what, err)
	}
	bank, err := h.parseExternal(data, "file:"+path)
	if err != nil {
		return nil, nil, &KongFPBankInvalidError{Err: err}
	}
	return data, bank, nil
}

func (h *KongFingerprintBanks) nextPath() string { return filepath.Join(h.dir, kongFPBankNextName) }
func (h *KongFingerprintBanks) prevPath() string { return filepath.Join(h.dir, kongFPBankPrevName) }

// Reload 换库：candidate（缺省）批准目录里的候选，prev 回滚到上一版，embedded 回到内置库。幂等：没有候选时返回 no_candidate，
// 目标与现行库摘要相同时返回 unchanged（candidate 只删掉候选，其余什么也不改），所以响应丢了可以直接重试。库本身无效时返回
// 错误，文件与现行库都不变；批准前的文件操作失败时返回错误，现行库不变。换上的库与巡测或哨兵不兼容时照样换，返回里写明谁缺什么。
func (h *KongFingerprintBanks) Reload(source string) (*KongFPBankReloadResult, error) {
	if source == "" {
		source = KongFPBankSourceCandidate
	}
	switch source {
	case KongFPBankSourceCandidate, KongFPBankSourcePrev, KongFPBankSourceEmbedded:
	default:
		return nil, ErrKongFPBankSource
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	before := h.Current()
	beforeSeq := h.syncedSeq.Load()
	res, target, err := h.reloadLocked(source, before)
	rec := &KongFPBankReload{At: time.Now().UTC(), Source: source}
	if err != nil {
		rec.Error = err.Error()
		slog.Warn("kong fingerprint: 换库失败，现行库不变", "source", source, "current", before.digest, "error", err)
	} else {
		res.Before.BaselineSeq = beforeSeq
		h.stMu.Lock()
		cb := h.onApproved
		h.stMu.Unlock()
		if res.Outcome == KongFPBankApproved && target != nil {
			if cb != nil {
				res.BaselineSeq = cb(target, func(seq int64) {
					h.cur.Store(target)
					h.syncedSeq.Store(seq)
				})
			} else {
				seq := h.syncedSeq.Add(1)
				h.cur.Store(target)
				res.BaselineSeq = seq
			}
		} else {
			res.BaselineSeq = h.syncedSeq.Load()
		}
		res.After.BaselineSeq = res.BaselineSeq
		rec.Outcome, rec.Digest = res.Outcome, res.After.Digest
		res.Consumers = h.consumerStatuses(h.Current())
		slog.Info("kong fingerprint: 换库", "source", source, "outcome", res.Outcome, "before", res.Before.Digest,
			"after", res.After.Digest, "unreleased", res.After.Unreleased, "baseline_seq", res.BaselineSeq, "consumers", res.Consumers)
	}
	h.stMu.Lock()
	h.last = rec
	h.stMu.Unlock()
	return res, err
}

func (h *KongFingerprintBanks) reloadLocked(source string, before *KongFingerprintBank) (*KongFPBankReloadResult, *KongFingerprintBank, error) {
	res := &KongFPBankReloadResult{Source: source, Outcome: KongFPBankUnchanged, Before: before.Info(), After: before.Info()}
	if h.dir == "" {
		switch {
		case source == KongFPBankSourceEmbedded:
			return res, nil, nil // 没用外部库时现行一定是内置库
		case h.configErr != nil:
			return nil, nil, h.configErr
		default:
			return nil, nil, ErrKongFPBankNotConfigured
		}
	}
	var target *KongFingerprintBank
	var data []byte
	var approve func() error
	var err error
	switch source {
	case KongFPBankSourceCandidate:
		next := h.nextPath()
		data, target, err = h.readExternal(next, "候选")
		if errors.Is(err, fs.ErrNotExist) {
			res.Outcome = KongFPBankNoCandidate
			return res, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		if target.digest == before.digest {
			if err := os.Remove(next); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, nil, fmt.Errorf("删除与现行库相同的候选: %w", err)
			}
			return res, nil, nil
		}
		approve = func() error {
			if err := h.savePrevLocked(); err != nil {
				return err
			}
			return h.rename(next, h.path)
		}
	case KongFPBankSourcePrev:
		data, target, err = h.readExternal(h.prevPath(), "上一版")
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, ErrKongFPBankNoPrev
		}
		if err != nil {
			return nil, nil, err
		}
		if target.digest == before.digest {
			return res, nil, nil
		}
		// 上一版原样留着：回滚的重试与现行库摘要相同，返回未变化，不会把撤下的库换回来。
		approve = func() error { return h.writeAtomic(h.path, data) }
	default:
		target, data = h.embedded, h.embeddedJSON
		if target.digest == before.digest {
			return res, nil, nil
		}
		approve = func() error {
			if err := h.savePrevLocked(); err != nil {
				return err
			}
			if err := os.Remove(h.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			return nil
		}
	}
	if err := approve(); err != nil {
		return nil, nil, fmt.Errorf("换库在批准之前失败，现行库不变: %w", err)
	}
	fromFile := source != KongFPBankSourceEmbedded
	if fromFile {
		target.source = "file:" + h.path
	}
	h.raw, h.fromFile = data, fromFile
	res.Outcome, res.After = KongFPBankApproved, target.Info()
	return res, target, nil
}

// savePrevLocked 在现行库来自 bank.json 时把它写成 bank.prev.json；现行是内置库（没设外部、显式回到内置、启动时 bank.json
// 坏掉回落）时上一版保持不动，坏文件不会顶掉曾经生效的那一版。
func (h *KongFingerprintBanks) savePrevLocked() error {
	if !h.fromFile {
		return nil
	}
	return h.writeAtomic(h.prevPath(), h.raw)
}

// writeAtomic 先写同目录的临时文件、落盘后再改名覆盖：任何时刻 path 要么是旧内容，要么是新内容。
func (h *KongFingerprintBanks) writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := kongWriteSynced(tmp, data); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := h.rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func kongWriteSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// kongReadBankFile 读一个库文件，超过上限的返回 errKongFPBankTooLarge。
func kongReadBankFile(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // G703：路径是 KONG_FINGERPRINT_BANK 所在目录里的固定文件名，源自部署环境的配置，不含用户输入
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, kongFPBankMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > kongFPBankMaxBytes {
		return nil, fmt.Errorf("%w：%s 超过 %d MiB", errKongFPBankTooLarge, path, kongFPBankMaxBytes>>20)
	}
	return data, nil
}

// attach 登记一个运行中的消费者与它的兼容检查（状态里据此按现行库算运行中或等待兼容库）。
func (h *KongFingerprintBanks) attach(name string, check func(*KongFingerprintBank) error) {
	h.stMu.Lock()
	defer h.stMu.Unlock()
	h.checks[name] = check
}

// attachReloadHooks 登记换库 approved 后的同步发布回调与当前 baseline_seq 读取器。
func (h *KongFingerprintBanks) attachReloadHooks(onApproved func(*KongFingerprintBank, func(int64)) int64, getSeq func() int64) {
	h.stMu.Lock()
	h.onApproved = onApproved
	h.baselineSeq = getSeq
	h.stMu.Unlock()
	if getSeq != nil {
		if seq := getSeq(); seq > 0 {
			h.syncedSeq.Store(seq)
		}
	}
}

func (h *KongFingerprintBanks) setSyncedSeq(seq int64) {
	if h != nil && seq > 0 {
		h.syncedSeq.Store(seq)
	}
}

// consumerStatuses 是巡测与哨兵相对 bank 的状态；没登记的（配置无效或明确关闭）是未启用。
func (h *KongFingerprintBanks) consumerStatuses(bank *KongFingerprintBank) map[string]KongFPConsumerStatus {
	h.stMu.Lock()
	defer h.stMu.Unlock()
	out := make(map[string]KongFPConsumerStatus, len(kongFPConsumerNames))
	for _, name := range kongFPConsumerNames {
		if check := h.checks[name]; check != nil {
			out[name] = kongFPConsumerState(check(bank))
		} else {
			out[name] = KongFPConsumerStatus{State: KongFPConsumerDisabled}
		}
	}
	return out
}

// Status 返回指纹库状态（固定现行库快照）。
func (h *KongFingerprintBanks) Status() KongFPBankStatus {
	_, st := h.Snapshot()
	return st
}

// Snapshot 原子返回同一时刻的现行库指针、世代号及其状态，供 /monitor 与巡测状态共享同一基线快照。
func (h *KongFingerprintBanks) Snapshot() (*KongFingerprintBank, KongFPBankStatus) {
	h.mu.Lock()
	bank := h.Current()
	seq := h.syncedSeq.Load()
	h.stMu.Lock()
	var last *KongFPBankReload
	if h.last != nil {
		rec := *h.last
		last = &rec
	}
	h.stMu.Unlock()
	h.mu.Unlock()
	info := bank.Info()
	info.BaselineSeq = seq
	st := KongFPBankStatus{Current: info, Dir: h.dir, LastReload: last, StartupError: h.startupErr,
		BaselineSeq: seq, Consumers: h.consumerStatuses(bank)}
	if h.dir != "" {
		st.Candidate, st.Prev = kongFPBankFileStatus(h.nextPath()), kongFPBankFileStatus(h.prevPath())
	}
	return bank, st
}

func kongFPBankFileStatus(path string) *KongFPBankFile {
	data, err := kongReadBankFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return &KongFPBankFile{Error: err.Error()}
	}
	sum := sha256.Sum256(data)
	return &KongFPBankFile{Digest: hex.EncodeToString(sum[:])}
}
