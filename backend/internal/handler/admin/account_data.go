package admin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"log/slog"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

const (
	dataType       = "sub2api-data"
	legacyDataType = "sub2api-bundle"
	dataVersion    = 1
	dataPageCap    = 1000
)

type DataPayload struct {
	Type       string        `json:"type,omitempty"`
	Version    int           `json:"version,omitempty"`
	ExportedAt string        `json:"exported_at"`
	Proxies    []DataProxy   `json:"proxies"`
	Accounts   []DataAccount `json:"accounts"`
	// SkippedShadows 记录导出时被排除的 spark 影子账号数量(见 ExportData)。仅作可见性提示,
	// 导入侧忽略该字段;omitempty 保持向后兼容。
	SkippedShadows int `json:"skipped_shadows,omitempty"`
}

type DataProxy struct {
	ProxyKey        string `json:"proxy_key"`
	Name            string `json:"name"`
	Protocol        string `json:"protocol"`
	Host            string `json:"host"`
	Port            int    `json:"port"`
	Username        string `json:"username,omitempty"`
	Password        string `json:"password,omitempty"`
	Status          string `json:"status"`
	ExpiresAt       *int64 `json:"expires_at,omitempty"`        // unix 秒，与 DataAccount.ExpiresAt 风格一致
	FallbackMode    string `json:"fallback_mode,omitempty"`     // none/direct/proxy
	BackupProxyName string `json:"backup_proxy_name,omitempty"` // 备用代理 name（跨实例按 name 反查）
	ExpiryWarnDays  int    `json:"expiry_warn_days,omitempty"`
}

// DataAccount 是管理员显式备份导出使用的账号结构，故意不走 dto.Account 的脱敏路径，
// Credentials 原文返回。这是"管理员备份"这一显式行为的一部分；如未来需要导出脱敏版本，
// 应新增独立结构而非修改这里。
// 注意:本结构不含 parent_account_id/quota_dimension——spark 影子账号在 ExportData 处被显式
// 排除(影子不持凭据、通用凭据型导入强制 credentials 非空无法重建父子链接),不在此表达。
// 影子的独立调度配置(priority/并发/分组/status 管理员可单独调)亦不在本备份范围,属已知局限
// (外审第6轮裁决:保持排除 + 前端警告,而非升级格式做完整往返)。
type DataAccount struct {
	Name                string         `json:"name"`
	Notes               *string        `json:"notes,omitempty"`
	Platform            string         `json:"platform"`
	Type                string         `json:"type"`
	Credentials         map[string]any `json:"credentials"`
	Extra               map[string]any `json:"extra,omitempty"`
	ProxyKey            *string        `json:"proxy_key,omitempty"`
	ProxyGroupName      *string        `json:"proxy_group_name,omitempty"`
	BPSProxyKeys        []string       `json:"bps_proxy_keys,omitempty"`
	OpenAIProxyKeys     []string       `json:"openai_proxy_keys,omitempty"`
	Concurrency         int            `json:"concurrency"`
	Priority            int            `json:"priority"`
	RateMultiplier      *float64       `json:"rate_multiplier,omitempty"`
	GroupRateMultiplier *float64       `json:"group_rate_multiplier,omitempty"`
	ExpiresAt           *int64         `json:"expires_at,omitempty"`
	AutoPauseOnExpired  *bool          `json:"auto_pause_on_expired,omitempty"`
}

type DataImportRequest struct {
	GroupIDs             []int64     `json:"group_ids"`
	Data                 DataPayload `json:"data"`
	SkipDefaultGroupBind *bool       `json:"skip_default_group_bind"`
}

type DataImportResult struct {
	ProxyCreated   int               `json:"proxy_created"`
	ProxyReused    int               `json:"proxy_reused"`
	ProxyFailed    int               `json:"proxy_failed"`
	AccountCreated int               `json:"account_created"`
	AccountFailed  int               `json:"account_failed"`
	Errors         []DataImportError `json:"errors,omitempty"`
}

type DataImportError struct {
	Kind           string `json:"kind"`
	Name           string `json:"name,omitempty"`
	ProxyKey       string `json:"proxy_key,omitempty"`
	ProxyGroupName string `json:"proxy_group_name,omitempty"`
	Message        string `json:"message"`
}

func buildProxyKey(protocol, host string, port int, username, password string) string {
	return fmt.Sprintf("%s|%s|%d|%s|%s", strings.TrimSpace(protocol), strings.TrimSpace(host), port, strings.TrimSpace(username), strings.TrimSpace(password))
}

// BPS groups use an exact, unambiguous identity independent of legacy proxy_key
// aliases. Credentials are significant byte-for-byte, including whitespace.
func buildBPSProxyKey(protocol, host string, port int, username, password string) string {
	tuple, _ := json.Marshal([5]string{protocol, host, strconv.Itoa(port), username, password})
	return fmt.Sprintf("bps-proxy-v1:%x", sha256.Sum256(tuple))
}

func (h *AccountHandler) ExportData(c *gin.Context) {
	ctx := c.Request.Context()

	selectedIDs, err := parseAccountIDs(c)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	accounts, err := h.resolveExportAccounts(ctx, selectedIDs, c)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	// 排除 spark 影子账号:影子不持凭据,通用凭据型导出无法表达父子链接、导入侧又强制 credentials
	// 非空——若混入会产出无法还原的坏备份(导入即失败)。影子的独立调度配置(priority/并发/分组/
	// status,管理员可单独调)随之不进备份,还原后需在重建的影子上重新调优;前端按 skipped_shadows
	// 提示用户(外审第5轮发现、第6轮裁决:保持排除 + 警告,不做完整往返)。
	skippedShadows := 0
	exportable := make([]service.Account, 0, len(accounts))
	for i := range accounts {
		if accounts[i].IsCredentialShadow() {
			skippedShadows++
			continue
		}
		exportable = append(exportable, accounts[i])
	}
	accounts = exportable
	if skippedShadows > 0 {
		slog.Info("export_skipped_spark_shadows", "count", skippedShadows)
	}

	includeProxies, err := parseIncludeProxies(c)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	if _, observer := service.ObserverGroupIDs(ctx); observer {
		includeProxies = false
	}
	var proxies []service.Proxy
	if includeProxies {
		proxies, err = h.resolveExportProxies(ctx, accounts)
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
	} else {
		proxies = []service.Proxy{}
	}

	proxyKeyByID := make(map[int64]string, len(proxies))
	bpsProxyKeyByID := make(map[int64]string, len(proxies))
	nonPortableBPSProxyIDs := make(map[int64]bool)
	for i := range proxies {
		p := proxies[i]
		key := buildProxyKey(p.Protocol, p.Host, p.Port, p.Username, p.Password)
		proxyKeyByID[p.ID] = key
		bpsProxyKeyByID[p.ID] = buildBPSProxyKey(p.Protocol, p.Host, p.Port, p.Username, p.Password)
		if strings.TrimSpace(p.MihomoNodeID) != "" {
			nonPortableBPSProxyIDs[p.ID] = true
		}
	}
	dataProxies := dataProxiesFromService(proxies)

	proxyGroupNameByID, err := h.resolveExportProxyGroupNames(ctx, accounts)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	dataAccounts := make([]DataAccount, 0, len(accounts))
	for i := range accounts {
		acc := accounts[i]
		extra := maps.Clone(service.RedactOpenAICodexTicketExtra(acc.Extra))
		// Database IDs are local to an instance. Backups carry stable proxy keys
		// so restoring into another database cannot silently select other exits.
		delete(extra, service.ExcelBPSProxyIDsKey)
		delete(extra, service.OpenAIProxyIDsKey)
		var bpsProxyKeys []string
		if includeProxies {
			for _, id := range acc.ExcelBPSRequestProxyIDs() {
				if nonPortableBPSProxyIDs[id] {
					response.ErrorFrom(c, infraerrors.BadRequest("BPS_PROXY_NOT_PORTABLE", "BPS proxy groups containing Mihomo nodes require manual reconfiguration after restore; export without proxies"))
					return
				}
				key, ok := bpsProxyKeyByID[id]
				if !ok {
					response.ErrorFrom(c, infraerrors.BadRequest("BPS_PROXY_NOT_FOUND", fmt.Sprintf("account %d selected BPS proxy %d not found", acc.ID, id)))
					return
				}
				bpsProxyKeys = append(bpsProxyKeys, key)
			}
		}
		var proxyKey *string
		if acc.ProxyID != nil {
			if key, ok := proxyKeyByID[*acc.ProxyID]; ok {
				proxyKey = &key
			}
		}
		var proxyGroupName *string
		if acc.ProxyGroupID != nil {
			if name, ok := proxyGroupNameByID[*acc.ProxyGroupID]; ok {
				proxyGroupName = &name
			}
		}
		var expiresAt *int64
		if acc.ExpiresAt != nil {
			v := acc.ExpiresAt.Unix()
			expiresAt = &v
		}
		dataAccounts = append(dataAccounts, DataAccount{
			Name:                acc.Name,
			Notes:               acc.Notes,
			Platform:            acc.Platform,
			Type:                acc.Type,
			Credentials:         acc.Credentials,
			Extra:               extra,
			ProxyKey:            proxyKey,
			ProxyGroupName:      proxyGroupName,
			BPSProxyKeys:        bpsProxyKeys,
			Concurrency:         acc.Concurrency,
			Priority:            acc.Priority,
			RateMultiplier:      acc.RateMultiplier,
			GroupRateMultiplier: acc.GroupRateMultiplier,
			ExpiresAt:           expiresAt,
			AutoPauseOnExpired:  &acc.AutoPauseOnExpired,
		})
		if _, explicit := acc.Extra[service.OpenAIProxyModeKey]; explicit {
			dataAccounts[len(dataAccounts)-1].OpenAIProxyKeys = bpsProxyKeys
			dataAccounts[len(dataAccounts)-1].BPSProxyKeys = nil
		}
	}

	payload := DataPayload{
		ExportedAt:     time.Now().UTC().Format(time.RFC3339),
		Proxies:        dataProxies,
		Accounts:       dataAccounts,
		SkippedShadows: skippedShadows,
	}

	response.Success(c, payload)
}

func (h *AccountHandler) ImportData(c *gin.Context) {
	var req DataImportRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	if _, observer := service.ObserverGroupIDs(c.Request.Context()); observer {
		if err := service.ValidateObserverGroupBindings(c.Request.Context(), req.GroupIDs); err != nil {
			response.ErrorFrom(c, err)
			return
		}
		if len(req.Data.Proxies) > 0 {
			response.Forbidden(c, "Observers cannot import proxy configurations")
			return
		}
		for _, account := range req.Data.Accounts {
			if (account.ProxyKey != nil && *account.ProxyKey != "") || len(account.BPSProxyKeys) > 0 || len(account.OpenAIProxyKeys) > 0 {
				response.Forbidden(c, "Observers cannot import proxy credentials")
				return
			}
		}
	}

	if err := validateDataHeader(req.Data); err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	executeAdminIdempotentJSON(c, "admin.accounts.import_data", req, service.DefaultWriteIdempotencyTTL(), func(ctx context.Context) (any, error) {
		return h.importData(ctx, req)
	})
}

func (h *AccountHandler) importData(ctx context.Context, req DataImportRequest) (DataImportResult, error) {
	skipDefaultGroupBind := true
	if req.SkipDefaultGroupBind != nil {
		skipDefaultGroupBind = *req.SkipDefaultGroupBind
	}

	dataPayload := req.Data
	result := DataImportResult{}

	existingProxies, err := h.listAllProxies(ctx)
	if err != nil {
		return result, err
	}

	bpsProxyKeyToID := make(map[string]int64, len(existingProxies))
	nonPortableBPSProxyKeys := make(map[string]bool)
	// Populate BPS identities only from actual destination records. The legacy
	// import may reuse a colliding/aliased proxy_key; it must not authorize a
	// different credential identity for a BPS account.
	registerBPSProxy := func(p service.Proxy) {
		key := buildBPSProxyKey(p.Protocol, p.Host, p.Port, p.Username, p.Password)
		bpsProxyKeyToID[key] = p.ID
		if strings.TrimSpace(p.MihomoNodeID) != "" {
			nonPortableBPSProxyKeys[key] = true
		}
	}
	proxyKeyToID, _ := importDataProxies(ctx, h.adminService, existingProxies, dataPayload.Proxies, &result, registerBPSProxy)

	// 收集需要异步设置隐私的 Antigravity OAuth 账号
	var privacyAccounts []*service.Account
	proxyGroupIDByName := make(map[string]*int64)

	for i := range dataPayload.Accounts {
		item := dataPayload.Accounts[i]
		if err := remapDataAccountBPSProxies(&item, bpsProxyKeyToID, nonPortableBPSProxyKeys); err != nil {
			result.AccountFailed++
			result.Errors = append(result.Errors, DataImportError{Kind: "account", Name: item.Name, Message: err.Error()})
			continue
		}
		if err := validateDataAccount(item); err != nil {
			result.AccountFailed++
			result.Errors = append(result.Errors, DataImportError{
				Kind:    "account",
				Name:    item.Name,
				Message: err.Error(),
			})
			continue
		}

		var proxyID *int64
		if item.ProxyKey != nil && *item.ProxyKey != "" {
			if id, ok := proxyKeyToID[*item.ProxyKey]; ok {
				proxyID = &id
			} else {
				result.AccountFailed++
				result.Errors = append(result.Errors, DataImportError{
					Kind:     "account",
					Name:     item.Name,
					ProxyKey: *item.ProxyKey,
					Message:  "proxy_key not found",
				})
				continue
			}
		}

		var proxyGroupID *int64
		if name := strings.TrimSpace(derefDataString(item.ProxyGroupName)); name != "" {
			if proxyID != nil {
				result.AccountFailed++
				result.Errors = append(result.Errors, DataImportError{
					Kind:           "account",
					Name:           item.Name,
					ProxyKey:       derefDataString(item.ProxyKey),
					ProxyGroupName: name,
					Message:        "proxy_key and proxy_group_name cannot both be set",
				})
				continue
			}
			id, lookupErr := h.resolveImportProxyGroupID(ctx, name, proxyGroupIDByName)
			if lookupErr != nil {
				return result, lookupErr
			}
			if id == nil {
				result.AccountFailed++
				result.Errors = append(result.Errors, DataImportError{
					Kind:           "account",
					Name:           item.Name,
					ProxyGroupName: name,
					Message:        "proxy_group_name not found",
				})
				continue
			}
			proxyGroupID = id
		}

		enrichCredentialsFromIDToken(&item)

		accountInput := &service.CreateAccountInput{
			OAuthImportSource:    service.OAuthImportJSON,
			Name:                 item.Name,
			Notes:                item.Notes,
			Platform:             item.Platform,
			Type:                 item.Type,
			Credentials:          item.Credentials,
			Extra:                item.Extra,
			ProxyID:              proxyID,
			ProxyGroupID:         proxyGroupID,
			Concurrency:          item.Concurrency,
			Priority:             item.Priority,
			RateMultiplier:       item.RateMultiplier,
			GroupRateMultiplier:  item.GroupRateMultiplier,
			GroupIDs:             req.GroupIDs,
			ExpiresAt:            item.ExpiresAt,
			AutoPauseOnExpired:   item.AutoPauseOnExpired,
			SkipDefaultGroupBind: skipDefaultGroupBind,
		}

		created, err := h.adminService.CreateAccount(ctx, accountInput)
		if err != nil {
			result.AccountFailed++
			result.Errors = append(result.Errors, DataImportError{
				Kind:    "account",
				Name:    item.Name,
				Message: err.Error(),
			})
			continue
		}
		// 收集 Antigravity OAuth 账号，稍后异步设置隐私
		if created.Platform == service.PlatformAntigravity && created.Type == service.AccountTypeOAuth {
			privacyAccounts = append(privacyAccounts, created)
		}
		h.scheduleGrokImportProbe(created)
		result.AccountCreated++
	}

	// 异步设置 Antigravity 隐私，避免大量导入时阻塞请求
	if len(privacyAccounts) > 0 {
		adminSvc := h.adminService
		go func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("import_antigravity_privacy_panic", "recover", r)
				}
			}()
			bgCtx := context.Background()
			for _, acc := range privacyAccounts {
				adminSvc.ForceAntigravityPrivacy(bgCtx, acc)
			}
			slog.Info("import_antigravity_privacy_done", "count", len(privacyAccounts))
		}()
	}

	return result, nil
}

func (h *AccountHandler) listAllProxies(ctx context.Context) ([]service.Proxy, error) {
	page := 1
	pageSize := dataPageCap
	var out []service.Proxy
	for {
		items, total, err := h.adminService.ListProxies(ctx, page, pageSize, "", "", "", "created_at", "desc")
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
		if len(out) >= int(total) || len(items) == 0 {
			break
		}
		page++
	}
	return out, nil
}

func (h *AccountHandler) listAccountsFiltered(ctx context.Context, platform, accountType, status, search string, groupID int64, privacyMode, sortBy, sortOrder string) ([]service.Account, error) {
	page := 1
	pageSize := dataPageCap
	var out []service.Account
	for {
		items, total, err := h.adminService.ListAccounts(ctx, page, pageSize, platform, accountType, status, search, groupID, privacyMode, sortBy, sortOrder)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
		if len(out) >= int(total) || len(items) == 0 {
			break
		}
		page++
	}
	return out, nil
}

func (h *AccountHandler) resolveExportAccounts(ctx context.Context, ids []int64, c *gin.Context) ([]service.Account, error) {
	if len(ids) > 0 {
		accounts, err := h.adminService.GetAccountsByIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		out := make([]service.Account, 0, len(accounts))
		for _, acc := range accounts {
			if acc == nil {
				continue
			}
			out = append(out, *acc)
		}
		return out, nil
	}

	platform := c.Query("platform")
	accountType := c.Query("type")
	status := c.Query("status")
	privacyMode := strings.TrimSpace(c.Query("privacy_mode"))
	search := strings.TrimSpace(c.Query("search"))
	sortBy := c.DefaultQuery("sort_by", "name")
	sortOrder := c.DefaultQuery("sort_order", "asc")
	if len(search) > 100 {
		search = search[:100]
	}

	groupID := int64(0)
	if groupIDStr := c.Query("group"); groupIDStr != "" {
		if groupIDStr == accountListGroupUngroupedQueryValue {
			groupID = service.AccountListGroupUngrouped
		} else {
			parsedGroupID, parseErr := strconv.ParseInt(groupIDStr, 10, 64)
			if parseErr != nil || parsedGroupID <= 0 {
				return nil, infraerrors.BadRequest("INVALID_GROUP_FILTER", "invalid group filter")
			}
			groupID = parsedGroupID
		}
	}

	return h.listAccountsFiltered(ctx, platform, accountType, status, search, groupID, privacyMode, sortBy, sortOrder)
}

func (h *AccountHandler) resolveExportProxies(ctx context.Context, accounts []service.Account) ([]service.Proxy, error) {
	if len(accounts) == 0 {
		return []service.Proxy{}, nil
	}

	seen := make(map[int64]struct{})
	ids := make([]int64, 0)
	for i := range accounts {
		accountIDs := accounts[i].ExcelBPSRequestProxyIDs()
		if accounts[i].ProxyID != nil {
			accountIDs = append(accountIDs, *accounts[i].ProxyID)
		}
		for _, id := range accountIDs {
			if id <= 0 {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return []service.Proxy{}, nil
	}

	proxies, err := h.adminService.GetProxiesByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	return expandBackupProxyChain(ctx, h.adminService, proxies)
}

func (h *AccountHandler) resolveExportProxyGroupNames(ctx context.Context, accounts []service.Account) (map[int64]string, error) {
	if len(accounts) == 0 {
		return map[int64]string{}, nil
	}
	seen := make(map[int64]struct{})
	ids := make([]int64, 0)
	for i := range accounts {
		if accounts[i].ProxyGroupID == nil {
			continue
		}
		id := *accounts[i].ProxyGroupID
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return map[int64]string{}, nil
	}
	groups, err := h.adminService.GetProxyGroupsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(groups))
	for i := range groups {
		if groups[i].ID <= 0 || strings.TrimSpace(groups[i].Name) == "" {
			continue
		}
		out[groups[i].ID] = groups[i].Name
	}
	return out, nil
}

func (h *AccountHandler) resolveImportProxyGroupID(ctx context.Context, name string, cache map[string]*int64) (*int64, error) {
	if cached, ok := cache[name]; ok {
		return cached, nil
	}
	group, err := h.adminService.FindProxyGroupByName(ctx, name)
	if err != nil {
		return nil, err
	}
	if group == nil || group.ID <= 0 {
		cache[name] = nil
		return nil, nil
	}
	id := group.ID
	cache[name] = &id
	return &id, nil
}

func derefDataString(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func remapDataAccountBPSProxies(item *DataAccount, proxyKeyToID map[string]int64, nonPortableKeys map[string]bool) error {
	if _, explicit := item.Extra[service.OpenAIProxyModeKey]; explicit {
		item.Extra = maps.Clone(item.Extra)
		delete(item.Extra, service.ExcelBPSProxyIDsKey)
		_, sourceIDs := item.Extra[service.OpenAIProxyIDsKey]
		if sourceIDs {
			return errors.New("openai_proxy_keys is required instead of source numeric proxy IDs")
		}
		if len(item.OpenAIProxyKeys) == 0 {
			if item.Extra[service.OpenAIProxyModeKey] == service.OpenAIProxyModeRequest {
				return errors.New("openai_proxy_keys is required for OpenAI request proxy configuration")
			}
			return nil
		}
		ids, err := remapDataProxyGroupKeys(item.OpenAIProxyKeys, proxyKeyToID, nonPortableKeys, "openai_proxy_keys")
		if err != nil {
			return err
		}
		item.Extra[service.OpenAIProxyIDsKey] = ids
		return nil
	}
	if _, sourceIDs := item.Extra[service.OpenAIProxyIDsKey]; sourceIDs || len(item.OpenAIProxyKeys) > 0 {
		return errors.New("openai_proxy_keys requires an explicit OpenAI proxy mode")
	}
	_, hasSourceIDs := item.Extra[service.ExcelBPSProxyIDsKey]
	if len(item.BPSProxyKeys) == 0 {
		if hasSourceIDs || item.Extra[service.ExcelBPSProxyModeKey] == service.ExcelBPSProxyModeRequest {
			return errors.New("bps_proxy_keys is required for BPS request proxy configuration")
		}
		return nil
	}
	ids, err := remapDataProxyGroupKeys(item.BPSProxyKeys, proxyKeyToID, nonPortableKeys, "bps_proxy_keys")
	if err != nil {
		return err
	}
	item.Extra = maps.Clone(item.Extra)
	if item.Extra == nil {
		item.Extra = make(map[string]any)
	}
	item.Extra[service.ExcelBPSProxyIDsKey] = ids
	return nil
}

func remapDataProxyGroupKeys(keys []string, proxyKeyToID map[string]int64, nonPortableKeys map[string]bool, field string) ([]int64, error) {
	ids := make([]int64, 0, len(keys))
	seen := make(map[int64]bool, len(keys))
	for _, key := range keys {
		if nonPortableKeys[key] {
			return nil, errors.New("proxy group maps to a local Mihomo node; manually reconfigure its exits")
		}
		id, ok := proxyKeyToID[key]
		if !ok {
			return nil, fmt.Errorf("%s contains a proxy that was not found", field)
		}
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	return ids, nil
}

func parseAccountIDs(c *gin.Context) ([]int64, error) {
	values := c.QueryArray("ids")
	if len(values) == 0 {
		raw := strings.TrimSpace(c.Query("ids"))
		if raw != "" {
			values = []string{raw}
		}
	}
	if len(values) == 0 {
		return nil, nil
	}

	ids := make([]int64, 0, len(values))
	for _, item := range values {
		for _, part := range strings.Split(item, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			id, err := strconv.ParseInt(part, 10, 64)
			if err != nil || id <= 0 {
				return nil, fmt.Errorf("invalid account id: %s", part)
			}
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func parseIncludeProxies(c *gin.Context) (bool, error) {
	raw := strings.TrimSpace(strings.ToLower(c.Query("include_proxies")))
	if raw == "" {
		return true, nil
	}
	switch raw {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return true, fmt.Errorf("invalid include_proxies value: %s", raw)
	}
}

func validateDataHeader(payload DataPayload) error {
	if payload.Type != "" && payload.Type != dataType && payload.Type != legacyDataType {
		return fmt.Errorf("unsupported data type: %s", payload.Type)
	}
	if payload.Version != 0 && payload.Version != dataVersion {
		return fmt.Errorf("unsupported data version: %d", payload.Version)
	}
	if payload.Proxies == nil {
		return errors.New("proxies is required")
	}
	if payload.Accounts == nil {
		return errors.New("accounts is required")
	}
	return nil
}

func validateDataProxy(item DataProxy) error {
	if strings.TrimSpace(item.Protocol) == "" {
		return errors.New("proxy protocol is required")
	}
	if strings.TrimSpace(item.Host) == "" {
		return errors.New("proxy host is required")
	}
	if item.Port <= 0 || item.Port > 65535 {
		return errors.New("proxy port is invalid")
	}
	switch item.Protocol {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("proxy protocol is invalid: %s", item.Protocol)
	}
	if item.Status != "" {
		normalizedStatus := normalizeProxyStatus(item.Status)
		if normalizedStatus != service.StatusActive && normalizedStatus != "inactive" {
			return fmt.Errorf("proxy status is invalid: %s", item.Status)
		}
	}
	return nil
}

func validateDataAccount(item DataAccount) error {
	if err := service.ValidateGatewayAccountIdentity(item.Platform, item.Type, item.Credentials); err != nil {
		return err
	}
	if strings.TrimSpace(item.Name) == "" {
		return errors.New("account name is required")
	}
	if strings.TrimSpace(item.Platform) == "" {
		return errors.New("account platform is required")
	}
	if strings.TrimSpace(item.Type) == "" {
		return errors.New("account type is required")
	}
	if len(item.Credentials) == 0 {
		return errors.New("account credentials is required")
	}
	switch item.Type {
	case service.AccountTypeOAuth, service.AccountTypeSetupToken, service.AccountTypeAPIKey, service.AccountTypeUpstream, service.AccountTypeGateway:
	default:
		return fmt.Errorf("account type is invalid: %s", item.Type)
	}
	if item.RateMultiplier != nil && *item.RateMultiplier < 0 {
		return errors.New("rate_multiplier must be >= 0")
	}
	if item.Concurrency < 0 {
		return errors.New("concurrency must be >= 0")
	}
	if item.Priority < 0 {
		return errors.New("priority must be >= 0")
	}
	return nil
}

func defaultProxyName(name string) string {
	if strings.TrimSpace(name) == "" {
		return "imported-proxy"
	}
	return name
}

// enrichCredentialsFromIDToken performs best-effort extraction of user info fields
// (email, plan_type, chatgpt_account_id, etc.) from id_token in credentials.
// Only applies to OpenAI OAuth accounts. Skips expired token errors silently.
// Existing credential values are never overwritten — only missing fields are filled.
func enrichCredentialsFromIDToken(item *DataAccount) {
	if item.Credentials == nil {
		return
	}
	// Only enrich OpenAI OAuth accounts
	platform := strings.ToLower(strings.TrimSpace(item.Platform))
	if platform != service.PlatformOpenAI {
		return
	}
	if strings.ToLower(strings.TrimSpace(item.Type)) != service.AccountTypeOAuth {
		return
	}

	idToken, _ := item.Credentials["id_token"].(string)
	if strings.TrimSpace(idToken) == "" {
		return
	}

	// DecodeIDToken skips expiry validation — safe for imported data
	claims, err := openai.DecodeIDToken(idToken)
	if err != nil {
		slog.Debug("import_enrich_id_token_decode_failed", "account", item.Name, "error", err)
		return
	}

	userInfo := claims.GetUserInfo()
	if userInfo == nil {
		return
	}

	// Fill missing fields only (never overwrite existing values)
	setIfMissing := func(key, value string) {
		if value == "" {
			return
		}
		if existing, _ := item.Credentials[key].(string); existing == "" {
			item.Credentials[key] = value
		}
	}

	setIfMissing("email", userInfo.Email)
	setIfMissing("plan_type", userInfo.PlanType)
	setIfMissing("chatgpt_account_id", userInfo.ChatGPTAccountID)
	setIfMissing("chatgpt_user_id", userInfo.ChatGPTUserID)
	setIfMissing("organization_id", userInfo.OrganizationID)
}

func normalizeProxyStatus(status string) string {
	normalized := strings.TrimSpace(strings.ToLower(status))
	switch normalized {
	case "":
		return ""
	case service.StatusActive:
		return service.StatusActive
	case "inactive", service.StatusDisabled:
		return "inactive"
	case "expired":
		// 导入 expired 代理按 inactive 处理，避免导入即触发到期改投逻辑
		return "inactive"
	default:
		return normalized
	}
}
