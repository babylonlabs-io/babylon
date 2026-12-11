package blockedmsgs

import (
	"testing"

	grpc1 "github.com/cosmos/gogoproto/grpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	bstypes "github.com/babylonlabs-io/babylon/v4/x/btcstaking/types"
)

type captureServer struct {
	sd *grpc.ServiceDesc
}

func (c *captureServer) RegisterService(sd *grpc.ServiceDesc, _ interface{}) { c.sd = sd }

// TestBlockedMethodsExistInServices fails if a release renames or drops one of
// the methods being filtered, which would otherwise silently restore the route.
func TestBlockedMethodsExistInServices(t *testing.T) {
	register := map[string]func(grpc1.Server){
		btcStakingMsgServiceName: func(s grpc1.Server) { bstypes.RegisterMsgServer(s, nil) },
	}

	for service, registerMsgServer := range register {
		capture := &captureServer{}
		registerMsgServer(capture)
		require.NotNil(t, capture.sd)
		require.Equal(t, service, capture.sd.ServiceName)

		declared := make(map[string]struct{}, len(capture.sd.Methods))
		for _, method := range capture.sd.Methods {
			declared[method.MethodName] = struct{}{}
		}

		for method := range blockedMethods[service] {
			require.Contains(t, declared, method, "%s no longer declares method %s", service, method)
		}
	}
}
