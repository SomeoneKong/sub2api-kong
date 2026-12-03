package service

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// 指纹巡测的配置（fork 专有，设计见 DESIGN-openai-fingerprint-monitor.md §8）。写错一律不启动巡测并记错误日志。

const (
	kongFPMDefaultModels   = "gpt-6.2-sol,gpt-6.2-astra"
	kongFPMDefaultInterval = 6 * time.Hour
	kongFPMDefaultNovelty  = 0.10
	kongFPMMinInterval     = time.Hour
)

// KongFingerprintMonitorConfig 是巡测的生效配置。
type KongFingerprintMonitorConfig struct {
	Enabled bool
	// Models 是目标模型：sol 线、astra 线各最多一个。
	Models []string
	// Interval 是平时时隙的间隔 T。
	Interval time.Duration
	// Novelty 是 novelty 的阈值。
	Novelty float64
}

// KongFingerprintMonitorConfigFromEnv 读环境变量。目标能不能在现行指纹库上测不在这里核对：开测前按现行库判断。
func KongFingerprintMonitorConfigFromEnv() (KongFingerprintMonitorConfig, error) {
	cfg := KongFingerprintMonitorConfig{Interval: kongFPMDefaultInterval, Novelty: kongFPMDefaultNovelty}
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("KONG_FINGERPRINT_MONITOR"))); v {
	case "", "on":
		cfg.Enabled = true // 缺省开启
	case "off":
	default:
		return cfg, fmt.Errorf("KONG_FINGERPRINT_MONITOR=%q 只能是 on 或 off", v)
	}
	models := strings.TrimSpace(os.Getenv("KONG_FINGERPRINT_MONITOR_MODELS"))
	if models == "" {
		models = kongFPMDefaultModels
	}
	parsed, err := kongFPMParseModels(models)
	if err != nil {
		return cfg, err
	}
	cfg.Models = parsed
	if v := strings.TrimSpace(os.Getenv("KONG_FINGERPRINT_MONITOR_INTERVAL")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < kongFPMMinInterval {
			return cfg, fmt.Errorf("KONG_FINGERPRINT_MONITOR_INTERVAL=%q 要是不小于 1 小时的时长（如 6h）", v)
		}
		cfg.Interval = d
	}
	if v := strings.TrimSpace(os.Getenv("KONG_FINGERPRINT_MONITOR_NOVELTY")); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || !(f > 0 && f < 1) {
			return cfg, fmt.Errorf("KONG_FINGERPRINT_MONITOR_NOVELTY=%q 要是 0 到 1 之间的数", v)
		}
		cfg.Novelty = f
	}
	return cfg, nil
}

// kongFPMParseModels 解析目标模型：每个都是 sol 线或 astra 线的模型（名字以 -sol 或 -astra 结尾），每条线最多一个。
// luna、terra 等其他线不能作目标：以 luna 为目标时正常回答会被归为降智。
func kongFPMParseModels(raw string) ([]string, error) {
	var out []string
	lines := map[string]string{}
	for _, m := range strings.Split(raw, ",") {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		line := kongFPMModelLine(m)
		if line == "" {
			return nil, fmt.Errorf("KONG_FINGERPRINT_MONITOR_MODELS 里的 %q 不是 sol 线或 astra 线的模型", m)
		}
		if prev, dup := lines[line]; dup {
			return nil, fmt.Errorf("KONG_FINGERPRINT_MONITOR_MODELS 里 %s 线有两个模型（%s、%s），换新版本时替换、不要追加", line, prev, m)
		}
		lines[line] = m
		out = append(out, m)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("KONG_FINGERPRINT_MONITOR_MODELS 是空的")
	}
	return out, nil
}

func kongFPMModelLine(model string) string {
	switch {
	case strings.HasSuffix(model, "-sol"):
		return "sol"
	case strings.HasSuffix(model, "-astra"):
		return "astra"
	}
	return ""
}

// validate 核对配置与指纹库兼容：目标模型都在库里，且都不是未发布类。不兼容时列出每个测不了的目标（这些目标的时隙
// 照样排，开测前跳过）。
func (c KongFingerprintMonitorConfig) validate(bank *KongFingerprintBank) error {
	var problems []string
	for _, m := range c.Models {
		switch {
		case !bank.HasModel(m):
			problems = append(problems, "库里没有配置的目标 "+m)
		case bank.IsUnreleased(m):
			problems = append(problems, "配置的目标 "+m+" 在库里是未发布类")
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "；"))
	}
	return nil
}
