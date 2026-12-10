package recoverylock

import (
	"context"
	"encoding/json"
	"errors"

	storetypes "cosmossdk.io/store/types"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	"github.com/cosmos/cosmos-sdk/codec/address"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
)

const ownerQueryGas = 1_000_000

// ContractReader resolves a contract's active code and current NFT ownership.
type ContractReader interface {
	GetContractInfo(context.Context, sdk.AccAddress) *wasmtypes.ContractInfo
	GetCodeInfo(context.Context, uint64) *wasmtypes.CodeInfo
	QuerySmart(context.Context, sdk.AccAddress, []byte) ([]byte, error)
}

// WasmServer checks the current code checksum and asset ownership immediately
// before executing a contract message.
type WasmServer struct {
	wasmtypes.MsgServer
	Policy Ante
	Reader ContractReader
}

func (w WasmServer) ExecuteContract(ctx context.Context, msg *wasmtypes.MsgExecuteContract) (*wasmtypes.MsgExecuteContractResponse, error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	if w.Policy.Config != nil && w.Policy.Config.active(sdkCtx) {
		if err := w.check(sdkCtx, msg); err != nil {
			return nil, err
		}
	}
	return w.MsgServer.ExecuteContract(ctx, msg)
}

// CheckSignedTransaction checks contract actions after fee and signature
// verification. ExecuteContract checks the live state again at execution.
func (w WasmServer) CheckSignedTransaction(ctx sdk.Context, tx sdk.Tx) error {
	if w.Policy.Config == nil || !w.Policy.active(ctx) {
		return nil
	}
	return w.checkMessages(ctx, tx.GetMsgs())
}

func (w WasmServer) checkMessages(ctx sdk.Context, messages []sdk.Msg) error {
	for _, msg := range messages {
		switch m := msg.(type) {
		case *wasmtypes.MsgExecuteContract:
			if err := w.check(ctx, m); err != nil {
				return err
			}
		case *authz.MsgExec:
			inner, err := m.GetMessages()
			if err != nil {
				return err
			}
			if err := w.checkMessages(ctx, inner); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w WasmServer) check(ctx sdk.Context, msg *wasmtypes.MsgExecuteContract) error {
	ac := address.NewBech32Codec(accountPrefix)
	contract, err := ac.StringToBytes(msg.Contract)
	if err != nil {
		return err
	}
	sender, err := ac.StringToBytes(msg.Sender)
	if err != nil {
		return err
	}
	if _, listed := w.Policy.Config.listed[string(sender)]; listed {
		if len(msg.Funds) != 0 {
			return errors.New("contract recovery messages cannot send attached funds")
		}
		info := w.Reader.GetContractInfo(ctx, contract)
		if info == nil {
			return errors.New("contract recovery requires a deployed contract")
		}
		code := w.Reader.GetCodeInfo(ctx, info.CodeID)
		if code == nil {
			return errors.New("contract recovery requires a deployed code checksum")
		}
		return w.Policy.checkContractExit(code.CodeHash, msg.Msg, sender)
	}

	var actions map[string]map[string]json.RawMessage
	if json.Unmarshal(msg.Msg, &actions) == nil {
		for _, action := range []string{"transfer_from", "send_from", "burn_from"} {
			var owner string
			if json.Unmarshal(actions[action]["owner"], &owner) == nil && w.Policy.Config.listedAddress(owner) {
				return errors.New("CW20 spending allowances of listed owners are restricted")
			}
		}
		for _, action := range []string{"transfer_nft", "send_nft", "burn", "approve", "revoke"} {
			var tokenID string
			if json.Unmarshal(actions[action]["token_id"], &tokenID) == nil && w.Policy.Config.listedAddress(w.owner(ctx, contract, tokenID)) {
				return errors.New("CW721 actions by approved accounts of listed owners are restricted")
			}
		}
	}
	return nil
}

func (w WasmServer) owner(ctx sdk.Context, contract sdk.AccAddress, tokenID string) string {
	payload, err := json.Marshal(map[string]map[string]string{"owner_of": {"token_id": tokenID}})
	if err != nil {
		return ""
	}
	meter := storetypes.NewGasMeter(ownerQueryGas)
	queryCtx := wasmtypes.WithTxContracts(ctx.WithGasMeter(meter), wasmtypes.NewTxContracts())
	response := w.queryOwner(queryCtx, contract, payload)
	ctx.GasMeter().ConsumeGas(meter.GasConsumedToLimit(), "recovery lock CW721 owner query")
	return response
}

func (w WasmServer) queryOwner(ctx sdk.Context, contract sdk.AccAddress, payload []byte) (owner string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if _, ok := recovered.(storetypes.ErrorOutOfGas); !ok {
				panic(recovered)
			}
			owner = ""
		}
	}()
	raw, err := w.Reader.QuerySmart(ctx, contract, payload)
	if err != nil {
		return ""
	}
	var result struct {
		Owner string `json:"owner"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return ""
	}
	return result.Owner
}
