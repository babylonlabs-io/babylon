package recoverylock

import (
	"bytes"
	"context"
	"errors"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/codec/address"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distributiontypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	factorytypes "github.com/strangelove-ventures/tokenfactory/x/tokenfactory/types"

	epochingtypes "github.com/babylonlabs-io/babylon/v4/x/epoching/types"
	incentivetypes "github.com/babylonlabs-io/babylon/v4/x/incentive/types"
)

// Ante checks recovery policy before the SDK deducts fees.
type Ante struct {
	Config       *Config
	Codec        codec.Codec
	Distribution func(context.Context, sdk.AccAddress) (sdk.AccAddress, error)
	Incentive    func(context.Context, sdk.AccAddress) (sdk.AccAddress, error)
	LastHeight   func() int64
}

// AnteHandle enforces the fee envelope for recovery messages.
func (a Ante) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	if a.Config == nil || !a.active(ctx) || len(tx.GetMsgs()) == 0 {
		return next(ctx, tx, simulate)
	}

	msgs := tx.GetMsgs()
	listed := false
	for _, msg := range msgs {
		involved, err := a.checkMessage(ctx, msg, false)
		if err != nil {
			return ctx, err
		}
		if involved && len(msgs) != 1 {
			switch msg.(type) {
			case *distributiontypes.MsgSetWithdrawAddress, *incentivetypes.MsgSetWithdrawAddress:
				return ctx, errors.New("set the recovery withdraw address in a separate transaction")
			}
		}
		listed = listed || involved
	}
	if err := a.checkFee(tx, listed); err != nil {
		return ctx, err
	}
	return next(ctx, tx, simulate)
}

func (a Ante) active(ctx sdk.Context) bool {
	if ctx.IsCheckTx() {
		height := ctx.BlockHeight()
		if height == 0 && a.LastHeight != nil {
			height = a.LastHeight()
		}
		ctx = ctx.WithBlockHeight(height + 1)
	}
	return a.Config.active(ctx)
}

func (a Ante) checkFee(tx sdk.Tx, listed bool) error {
	protoTx, ok := tx.(interface{ GetProtoTx() *txtypes.Tx })
	if !ok {
		if listed {
			return errors.New("recovery requires a signed fee payer")
		}
		return nil
	}

	fee := protoTx.GetProtoTx().GetAuthInfo().GetFee()
	addr := address.NewBech32Codec(accountPrefix)
	for _, field := range []string{fee.GetPayer(), fee.GetGranter()} {
		if field == "" {
			continue
		}
		b, err := addr.StringToBytes(field)
		if err != nil {
			return err
		}
		if _, found := a.Config.listed[string(b)]; found {
			return errors.New("listed accounts cannot pay transaction fees")
		}
	}
	if !listed {
		return nil
	}
	payer, err := addr.StringToBytes(fee.GetPayer())
	if err != nil {
		return err
	}
	_, approved := a.Config.payers[string(payer)]
	if !approved || fee.GetGranter() != "" {
		return errors.New("recovery requires a configured fee payer and no fee granter")
	}
	if len(fee.Amount) != 1 || fee.Amount[0].Denom != "ubbn" || !fee.Amount[0].IsPositive() {
		return errors.New("recovery requires a positive ubbn fee")
	}
	return nil
}

func (a Ante) checkMessage(ctx sdk.Context, msg sdk.Msg, nested bool) (bool, error) {
	var debit string
	switch m := msg.(type) {
	case *factorytypes.MsgBurn:
		debit = m.BurnFromAddress
	case *factorytypes.MsgForceTransfer:
		debit = m.TransferFromAddress
	}
	if a.Config.listedAddress(debit) {
		return true, errors.New("tokenfactory debit of a listed account is restricted")
	}
	signers, _, err := a.Codec.GetMsgV1Signers(msg)
	if err != nil {
		return false, err
	}
	involved := false
	for _, signer := range signers {
		if _, found := a.Config.listed[string(signer)]; !found {
			continue
		}
		involved = true
		if nested {
			return true, errors.New("recovery messages require top-level execution")
		}
		if err := a.checkRule(ctx, msg, signer); err != nil {
			return true, err
		}
	}
	if exec, ok := msg.(*authz.MsgExec); ok {
		msgs, err := exec.GetMessages()
		if err != nil {
			return false, err
		}
		for _, inner := range msgs {
			if _, err := a.checkMessage(ctx, inner, true); err != nil {
				return false, err
			}
		}
	}
	return involved, nil
}

func (a Ante) checkRule(ctx sdk.Context, msg sdk.Msg, signer sdk.AccAddress) error {
	switch m := msg.(type) {
	case *wasmtypes.MsgExecuteContract:
		if len(m.Funds) != 0 {
			return errors.New("contract recovery messages cannot send attached funds")
		}
		// The message server checks the current checksum before execution.
		return nil
	case *authz.MsgRevoke:
		// The message's signer is the granter whose grant is revoked.
		return nil
	case *banktypes.MsgSend:
		return a.checkDestination(m.ToAddress, nil)
	case *banktypes.MsgMultiSend:
		for _, output := range m.Outputs {
			if err := a.checkDestination(output.Address, nil); err != nil {
				return err
			}
		}
		return nil
	case *distributiontypes.MsgSetWithdrawAddress:
		return a.checkDestination(m.WithdrawAddress, signer)
	case *incentivetypes.MsgSetWithdrawAddress:
		return a.checkDestination(m.WithdrawAddress, signer)
	case *distributiontypes.MsgWithdrawDelegatorReward, *distributiontypes.MsgWithdrawValidatorCommission, *epochingtypes.MsgWrappedUndelegate:
		return a.checkWithdraw(ctx, signer, a.Distribution)
	case *incentivetypes.MsgWithdrawReward:
		return a.checkWithdraw(ctx, signer, a.Incentive)
	default:
		return errors.New("message is restricted by the recovery lock")
	}
}

func (a Ante) checkDestination(value string, self sdk.AccAddress) error {
	dst, err := address.NewBech32Codec(accountPrefix).StringToBytes(value)
	if err != nil {
		return err
	}
	return a.checkAddress(dst, self)
}

func (a Ante) checkAddress(dst, self sdk.AccAddress) error {
	if bytes.Equal(dst, a.Config.recovery) || (len(self) != 0 && bytes.Equal(dst, self)) {
		return nil
	}
	return errors.New("destination is restricted by the recovery lock")
}

func (a Ante) checkWithdraw(ctx sdk.Context, signer sdk.AccAddress, get func(context.Context, sdk.AccAddress) (sdk.AccAddress, error)) error {
	dst, err := get(ctx, signer)
	if err != nil {
		return err
	}
	return a.checkAddress(dst, signer)
}
