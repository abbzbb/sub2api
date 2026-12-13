package service

import (
	"context"
	"net/http"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

type accountProxyLookup interface {
	GetByID(ctx context.Context, id int64) (*Proxy, error)
}

// 强制静态代理优先。普通账号可使用已加载的代理组成员，组耗尽时禁止直连。
func resolveAccountProxyURL(ctx context.Context, proxyRepo accountProxyLookup, account *Account) (string, error) {
	if account == nil {
		return "", nil
	}
	if raw, required, err := requiredOAuthMaintenanceProxy(ctx, account, proxyRepo); required || err != nil {
		return raw, err
	}
	if account.RequireInitialProxy() {
		if proxyRepo != nil {
			return resolveInitialProxy(ctx, account, proxyRepo)
		}
		if err := account.ValidateInitialProxy(); err != nil {
			return "", err
		}
		return account.ProxyURL(), nil
	}
	if account.Proxy != nil && strings.TrimSpace(account.Proxy.Host) != "" {
		return account.ProxyURL(), nil
	}
	if account.ProxyGroupID != nil || account.ProxyGroupExhausted {
		return "", ErrProxyGroupNoHealthyMember
	}
	if account.ProxyID == nil {
		return "", nil
	}
	if proxyRepo == nil {
		// 占位 Proxy（无 host）返回空串 = 直连。当前无生产路径会构造无 host 的 Proxy。
		// 有 host 的 Proxy 已在函数开头返回。
		if account.Proxy != nil {
			return "", nil
		}
		return "", infraerrors.New(http.StatusServiceUnavailable, "ACCOUNT_PROXY_UNAVAILABLE", "proxy repository is not available")
	}
	proxy, err := proxyRepo.GetByID(ctx, *account.ProxyID)
	if err != nil {
		return "", err
	}
	if proxy == nil {
		return "", ErrProxyNotFound
	}
	return proxy.URL(), nil
}

// rejectUnschedulableHydratedProxyAccount 在调度选中账号 hydrate 之后复查代理组。
// 缓存命中路径可能只带 ProxyGroupID / ProxyGroupExhausted，完整 payload 仍可能 Proxy==nil。
func rejectUnschedulableHydratedProxyAccount(account *Account) error {
	if account == nil {
		return nil
	}
	if account.ProxyGroupExhausted {
		return ErrProxyGroupNoHealthyMember
	}
	if account.ProxyGroupID != nil && (account.Proxy == nil || strings.TrimSpace(account.Proxy.Host) == "") {
		return ErrProxyGroupNoHealthyMember
	}
	return nil
}

func accountProxyBindingConflict(proxyID, proxyGroupID *int64) bool {
	return proxyID != nil && *proxyID > 0 && proxyGroupID != nil && *proxyGroupID > 0
}
