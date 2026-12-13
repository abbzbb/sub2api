//go:build unit

package service

import (
	"context"
	"testing"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/stretchr/testify/require"
)

type pendingRefundWallet struct {
	UserRepository
	available float64
}

func (w *pendingRefundWallet) DeductRefundBalance(ctx context.Context, id int64, amount float64, allowPartial bool) (float64, error) {
	if w.available < amount && !allowPartial {
		return 0, nil
	}
	tx := dbent.TxFromContext(ctx)
	err := tx.User.UpdateOneID(id).AddBalance(-amount).Exec(ctx)
	return amount, err
}

func TestPendingWalletRefundStopsBeforeProviderOnShortfall(t *testing.T) {
	ctx := context.Background()
	client, svc, plan, provider := heldRefundFixture(t)
	wallet := &pendingRefundWallet{available: 10}
	svc.userRepo = wallet
	result, err := svc.ExecuteRefund(ctx, plan)
	require.NoError(t, err)
	require.True(t, result.RequireForce)
	require.Empty(t, provider.keys)
	fresh, err := client.PaymentOrder.Get(ctx, plan.OrderID)
	require.NoError(t, err)
	require.Equal(t, OrderStatusCompleted, fresh.Status)
	user, err := client.User.Get(ctx, plan.Order.UserID)
	require.NoError(t, err)
	require.Equal(t, 100.0, user.Balance)
	require.Equal(t, 7.0, user.FrozenBalance)

	wallet.available = 100
	_, err = svc.ExecuteRefund(ctx, plan)
	require.NoError(t, err)
	require.Len(t, provider.keys, 1)
	user, err = client.User.Get(ctx, plan.Order.UserID)
	require.NoError(t, err)
	require.Zero(t, user.Balance)
	require.Equal(t, 107.0, user.FrozenBalance)
}
