package recoverylock

import (
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	gogogrpc "github.com/cosmos/gogoproto/grpc"
	"google.golang.org/grpc"
)

// MsgServices guards the Wasm message service registered with BaseApp.
type MsgServices struct {
	Inner gogogrpc.Server
	Wasm  WasmServer
}

func (s MsgServices) RegisterService(desc *grpc.ServiceDesc, server any) {
	if s.Wasm.Policy.Config != nil && desc.ServiceName == "cosmwasm.wasm.v1.Msg" {
		wrapper := s.Wasm
		wrapper.MsgServer = server.(wasmtypes.MsgServer)
		server = wrapper
	}
	s.Inner.RegisterService(desc, server)
}
