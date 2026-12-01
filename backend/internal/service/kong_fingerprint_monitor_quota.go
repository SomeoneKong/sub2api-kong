package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// 指纹巡测自己的额度读取（设计见 DESIGN-openai-fingerprint-monitor.md §1）。与管理后台"刷新额度"用同一个用量接口、
// 同一段窗口转换写回、同一把账号锁；区别在取凭据：用账号存着的 access token（与指纹测试同口径），不经 token provider——
// 那条路在令牌过期又没有刷新令牌时会把账号置为错误、关掉调度，账号若被哨兵停调着，持有记录也会随之被清掉。代理严格解析，
// 解析失败不退回直连。只查用量，不查重置卡、不触发自动用卡。
//
// 返回的错误只有分类（哪一步、上游状态码），不带底层错误原文：代理解析与客户端构造的错误可能含完整的代理 URL（连同认证信息），
// 而这些错误会进日志、写进巡测的读取记录。

// kongFPMProxyResolver 把代理 id 解析成 URL，解析不了就报错（指纹测试的上游访问层实现了它）。
type kongFPMProxyResolver interface {
	ResolveProxyURL(ctx context.Context, proxyID *int64) (string, error)
}

// KongFPMQuotaReader 是巡测的额度读取。
type KongFPMQuotaReader struct {
	quota   *OpenAIQuotaService
	proxies kongFPMProxyResolver
}

// NewKongFPMQuotaReader 创建巡测的额度读取。
func NewKongFPMQuotaReader(quota *OpenAIQuotaService, proxies kongFPMProxyResolver) *KongFPMQuotaReader {
	return &KongFPMQuotaReader{quota: quota, proxies: proxies}
}

// Read 查一次用量并写回账号读数，返回这次的响应。写回失败只记日志：准入只看这次的响应。
func (r *KongFPMQuotaReader) Read(ctx context.Context, account *Account) (*OpenAIQuotaUsage, error) {
	if r == nil || r.quota == nil || r.quota.privacyClientFactory == nil || r.proxies == nil {
		return nil, fmt.Errorf("额度服务不可用")
	}
	proxyURL, err := r.proxies.ResolveProxyURL(ctx, account.ProxyID)
	if err != nil {
		return nil, errors.New("代理不可用")
	}
	defer KongQuotaAccountLock(ctx, account.ID)()
	usage, err := r.quota.kongQueryUsageStoredToken(ctx, account, proxyURL)
	if err != nil {
		return nil, err
	}
	if err := r.quota.CacheCreditsSnapshot(ctx, account.ID, usage); err != nil {
		slog.Warn("kong fingerprint monitor: 额度读数写回失败", "account_id", account.ID, "error", err)
	}
	return usage, nil
}

// kongQueryUsageStoredToken 用账号存着的 access token 查一次用量接口。凭据不可用时报错，不改账号。
func (s *OpenAIQuotaService) kongQueryUsageStoredToken(ctx context.Context, account *Account, proxyURL string) (*OpenAIQuotaUsage, error) {
	if account == nil || !account.IsOpenAIOAuth() || account.IsShadow() || account.IsOpenAIAgentIdentity() {
		return nil, fmt.Errorf("账号不在巡测的额度读取范围内")
	}
	token, err := kongFingerprintAccessToken(account)
	if err != nil {
		return nil, errors.New("没有可用的访问令牌")
	}
	chatGPTAccountID := strings.TrimSpace(account.GetCredential("chatgpt_account_id"))
	if chatGPTAccountID == "" {
		chatGPTAccountID = strings.TrimSpace(account.GetCredential("organization_id"))
	}
	if chatGPTAccountID == "" {
		return nil, errors.New("缺少 chatgpt_account_id")
	}
	client, err := s.privacyClientFactory(proxyURL)
	if err != nil {
		return nil, errors.New("构造上游客户端失败")
	}
	callCtx, cancel := context.WithTimeout(ctx, openaiQuotaUpstreamTimeout)
	defer cancel()
	var payload OpenAIQuotaUsage
	resp, err := client.R().
		SetContext(callCtx).
		SetHeaders(buildCodexCommonHeaders(token, chatGPTAccountID, account.IsChatGPTAccountFedRAMP())).
		SetSuccessResult(&payload).
		Get(chatGPTUsageURL)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("查用量超时")
		}
		return nil, errors.New("查用量请求失败")
	}
	if !resp.IsSuccessState() {
		return nil, fmt.Errorf("查用量: 上游返回 %d", resp.StatusCode)
	}
	payload.FetchedAt = time.Now().Unix()
	return &payload, nil
}
