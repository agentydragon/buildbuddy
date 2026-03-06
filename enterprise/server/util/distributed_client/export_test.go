package distributed_client

import (
	"context"

	dcpb "github.com/buildbuddy-io/buildbuddy/proto/distributed_cache"
	rspb "github.com/buildbuddy-io/buildbuddy/proto/resource"
	"github.com/buildbuddy-io/buildbuddy/server/interfaces"
	"github.com/buildbuddy-io/buildbuddy/server/util/rpcutil"
)

func NewStreamWriteCloserForTest(ctx context.Context, cancel context.CancelFunc, stream dcpb.DistributedCache_WriteClient, peer string, r *rspb.ResourceName) interfaces.CommittedWriteCloser {
	return &streamWriteCloser{
		cancelFunc: cancel,
		sender:     rpcutil.NewSender[*dcpb.WriteRequest, *dcpb.WriteResponse](ctx, stream),
		stream:     stream,
		peer:       peer,
		r:          r,
	}
}
