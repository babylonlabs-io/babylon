package recoverylock

import (
	"bytes"
	"context"
	"errors"

	"github.com/cosmos/cosmos-sdk/baseapp"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authante "github.com/cosmos/cosmos-sdk/x/auth/ante"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
)

// Router checks the effective signers of internally dispatched messages.
type Router struct {
	Inner  baseapp.MessageRouter
	Policy Ante
}

func (r Router) Handler(msg sdk.Msg) baseapp.MsgServiceHandler {
	return r.wrap(r.Inner.Handler(msg))
}

func (r Router) HandlerByTypeURL(typeURL string) baseapp.MsgServiceHandler {
	return r.wrap(r.Inner.HandlerByTypeURL(typeURL))
}

func (r Router) wrap(next baseapp.MsgServiceHandler) baseapp.MsgServiceHandler {
	if next == nil {
		return nil
	}
	return func(ctx sdk.Context, msg sdk.Msg) (*sdk.Result, error) {
		if r.Policy.Config != nil && r.Policy.Config.active(ctx) {
			if _, err := r.Policy.checkMessage(ctx, msg, true); err != nil {
				return nil, err
			}
		}
		return next(ctx, msg)
	}
}

// FeeGrants rejects use of fee allowances issued by a listed account.
type FeeGrants struct {
	authante.FeegrantKeeper
	Config *Config
}

func (g FeeGrants) UseGrantedFees(ctx context.Context, granter, grantee sdk.AccAddress, fee sdk.Coins, msgs []sdk.Msg) error {
	if g.Config != nil && g.Config.active(sdk.UnwrapSDKContext(ctx)) {
		if _, listed := g.Config.listed[string(granter)]; listed {
			return errors.New("fee grants of listed accounts are restricted")
		}
	}
	return g.FeegrantKeeper.UseGrantedFees(ctx, granter, grantee, fee, msgs)
}

// SendRestriction limits bank sends from listed accounts to recovery.
func (c *Config) SendRestriction() banktypes.SendRestrictionFn {
	return func(ctx context.Context, from, to sdk.AccAddress, _ sdk.Coins) (sdk.AccAddress, error) {
		if c == nil || !c.active(sdk.UnwrapSDKContext(ctx)) {
			return to, nil
		}
		if _, listed := c.listed[string(from)]; listed && !bytes.Equal(to, c.recovery) {
			return nil, errors.New("bank destination is restricted by the recovery lock")
		}
		return to, nil
	}
}
