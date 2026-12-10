package recoverylock

import (
	"context"
	"errors"

	sdk "github.com/cosmos/cosmos-sdk/types"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
)

// BankAccounts guards the keeper entry points that debit an account into
// a module balance.
type BankAccounts struct {
	bankkeeper.Keeper
	Config *Config
}

func (b BankAccounts) check(ctx context.Context, address sdk.AccAddress) error {
	if b.Config.active(sdk.UnwrapSDKContext(ctx)) {
		if _, listed := b.Config.listed[string(address)]; listed {
			return errors.New("module debit of a listed account is restricted")
		}
	}
	return nil
}

func (b BankAccounts) SendCoinsFromAccountToModule(ctx context.Context, from sdk.AccAddress, to string, coins sdk.Coins) error {
	if err := b.check(ctx, from); err != nil {
		return err
	}
	return b.Keeper.SendCoinsFromAccountToModule(ctx, from, to, coins)
}

func (b BankAccounts) DelegateCoinsFromAccountToModule(ctx context.Context, from sdk.AccAddress, to string, coins sdk.Coins) error {
	if err := b.check(ctx, from); err != nil {
		return err
	}
	return b.Keeper.DelegateCoinsFromAccountToModule(ctx, from, to, coins)
}

func (b BankAccounts) DelegateCoins(ctx context.Context, from, to sdk.AccAddress, coins sdk.Coins) error {
	if err := b.check(ctx, from); err != nil {
		return err
	}
	return b.Keeper.DelegateCoins(ctx, from, to, coins)
}
