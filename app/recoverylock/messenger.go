package recoverylock

import (
	"encoding/json"
	"errors"

	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmvmtypes "github.com/CosmWasm/wasmvm/v2/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	factorybindings "github.com/strangelove-ventures/tokenfactory/x/tokenfactory/bindings/types"
)

type factoryMessenger struct {
	wasmkeeper.Messenger
	config *Config
}

func (m factoryMessenger) DispatchMsg(ctx sdk.Context, contract sdk.AccAddress, port string, msg wasmvmtypes.CosmosMsg) ([]sdk.Event, [][]byte, [][]*codectypes.Any, error) {
	if m.config.active(ctx) && len(msg.Custom) != 0 {
		var custom factorybindings.TokenFactoryMsg
		if json.Unmarshal(msg.Custom, &custom) == nil {
			if custom.BurnTokens != nil && m.config.listedAddress(custom.BurnTokens.BurnFromAddress) {
				return nil, nil, nil, errors.New("tokenfactory burn of a listed account is restricted")
			}
			if custom.ForceTransfer != nil && m.config.listedAddress(custom.ForceTransfer.FromAddress) {
				return nil, nil, nil, errors.New("tokenfactory transfer of a listed account is restricted")
			}
		}
	}
	return m.Messenger.DispatchMsg(ctx, contract, port, msg)
}

// FactoryMessenger checks Wasm custom tokenfactory messages before dispatch.
func (c *Config) FactoryMessenger(inner wasmkeeper.Messenger) wasmkeeper.Messenger {
	return factoryMessenger{Messenger: inner, config: c}
}
