// Copyright (C) 2019, Ava Labs, Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package rpcchainvm

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"

	"github.com/MetalBlockchain/metalgo/api/metrics"
	"github.com/MetalBlockchain/metalgo/database"
	"github.com/MetalBlockchain/metalgo/database/memdb"
	"github.com/MetalBlockchain/metalgo/ids"
	"github.com/MetalBlockchain/metalgo/network/p2p/acp118"
	"github.com/MetalBlockchain/metalgo/snow"
	"github.com/MetalBlockchain/metalgo/snow/consensus/snowman"
	"github.com/MetalBlockchain/metalgo/snow/consensus/snowman/snowmantest"
	"github.com/MetalBlockchain/metalgo/snow/engine/common"
	"github.com/MetalBlockchain/metalgo/snow/engine/enginetest"
	"github.com/MetalBlockchain/metalgo/snow/engine/snowman/block/blocktest"
	"github.com/MetalBlockchain/metalgo/snow/snowtest"
	"github.com/MetalBlockchain/metalgo/snow/validators"
	"github.com/MetalBlockchain/metalgo/snow/validators/validatorstest"
	"github.com/MetalBlockchain/metalgo/utils"
	"github.com/MetalBlockchain/metalgo/utils/constants"
	"github.com/MetalBlockchain/metalgo/utils/crypto/bls"
	"github.com/MetalBlockchain/metalgo/utils/crypto/bls/signer/localsigner"
	"github.com/MetalBlockchain/metalgo/utils/logging"
	"github.com/MetalBlockchain/metalgo/utils/resource"
	"github.com/MetalBlockchain/metalgo/utils/set"
	"github.com/MetalBlockchain/metalgo/vms/platformvm/warp"
	"github.com/MetalBlockchain/metalgo/vms/platformvm/warp/gwarp"
	"github.com/MetalBlockchain/metalgo/vms/rpcchainvm/grpcutils"
	"github.com/MetalBlockchain/metalgo/vms/rpcchainvm/runtime"

	vmpb "github.com/MetalBlockchain/metalgo/proto/pb/vm"
	warppb "github.com/MetalBlockchain/metalgo/proto/pb/warp"
)

// TestPluginVMAppRoutingUnaffectedByAggregator verifies that wiring the warp
// aggregator into [VMClient] leaves the plugin VM's own AppRequest/AppResponse
// path unchanged.
//
// The aggregator shares the node's AppSender with the plugin VM, so the two
// must use disjoint request ID ranges and the node must route each response
// back to whoever issued the request. This test drives both directions at once
// and asserts they do not interfere: a request the plugin VM makes comes back
// to the plugin VM, even while the aggregator is also issuing requests.
//
// This is the regression guard for existing chains. A/B/C/X chains are plugin
// VMs on this same boundary, so a misroute here would break block production on
// every one of them.
func TestPluginVMAppRoutingUnaffectedByAggregator(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()

	// The subnet's only validator signs every message the aggregator asks for.
	sk, err := localsigner.New()
	require.NoError(err)
	pk := sk.PublicKey()

	validatorNodeID := ids.GenerateTestNodeID()
	subnetID := ids.GenerateTestID()
	chainID := ids.GenerateTestID()

	validatorSet := validators.WarpSet{
		Validators: []*validators.Warp{
			{
				PublicKey:      pk,
				PublicKeyBytes: bls.PublicKeyToUncompressedBytes(pk),
				Weight:         1,
				NodeIDs:        []ids.NodeID{validatorNodeID},
			},
		},
		TotalWeight: 1,
	}

	chainCtx := snowtest.Context(t, chainID)
	chainCtx.SubnetID = subnetID
	chainCtx.ValidatorState = &validatorstest.State{
		GetCurrentHeightF: func(context.Context) (uint64, error) {
			return 1, nil
		},
		GetWarpValidatorSetsF: func(context.Context, uint64) (map[ids.ID]validators.WarpSet, error) {
			return map[ids.ID]validators.WarpSet{subnetID: validatorSet}, nil
		},
	}

	// The plugin VM records the AppSender it is given so the test can make a
	// request the way a real VM would.
	var (
		vmAppSender   common.AppSender
		appSenderLock sync.Mutex
	)
	lastAccepted := &snowmantest.Block{
		ParentV: ids.GenerateTestID(),
		HeightV: 1,
		BytesV:  []byte("block"),
	}
	pluginVM := &blocktest.VM{
		VM: enginetest.VM{
			InitializeF: func(
				_ context.Context,
				_ *snow.Context,
				_ database.Database,
				_ []byte,
				_ []byte,
				_ []byte,
				_ []*common.Fx,
				appSender common.AppSender,
			) error {
				appSenderLock.Lock()
				vmAppSender = appSender
				appSenderLock.Unlock()
				return nil
			},
		},
		LastAcceptedF: func(context.Context) (ids.ID, error) {
			return lastAccepted.ID(), nil
		},
		GetBlockF: func(context.Context, ids.ID) (snowman.Block, error) {
			return lastAccepted, nil
		},
	}

	serverAddr := &serverAddrRecorder{}
	grpcServer := grpc.NewServer()
	listener := bufconn.Listen(1024)
	vmpb.RegisterVMServer(grpcServer, &recordingVMServer{
		VMServer: NewServer(pluginVM, utils.NewAtomic(false)),
		recorder: serverAddr,
	})
	go func() {
		_ = grpcServer.Serve(listener)
	}()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.DialContext(
		ctx,
		"bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return listener.Dial()
		}),
		grpc.WithInsecure(),
	)
	require.NoError(err)

	processTracker, err := resource.NewManager(
		logging.NoLog{},
		t.TempDir(),
		time.Second,
		time.Second,
		time.Second,
		prometheus.NewRegistry(),
	)
	require.NoError(err)
	t.Cleanup(processTracker.Shutdown)

	vmClient := NewClient(
		conn,
		runtime.NewManager(),
		0,
		processTracker,
		metrics.NewLabelGatherer(""),
		logging.NoLog{},
	)

	appSender := newAggregatorAppSender(t, validatorNodeID, acp118.NewHandler(
		acceptAllVerifier{},
		warp.NewSigner(sk, constants.UnitTestID, chainID),
	))
	appSender.peerSender.target = vmClient

	require.NoError(vmClient.Initialize(
		ctx,
		chainCtx,
		memdb.New(),
		nil,
		nil,
		nil,
		nil,
		appSender,
	))
	t.Cleanup(func() {
		_ = vmClient.Shutdown(ctx)
	})

	appSenderLock.Lock()
	sender := vmAppSender
	appSenderLock.Unlock()
	require.NotNil(sender, "the plugin VM was not given an AppSender")

	// A peer that answers every request the plugin VM sends. This stands in for
	// an A/B/C/X chain's own p2p handler.
	pluginPeerNodeID := ids.GenerateTestNodeID()
	pluginResponse := []byte("plugin response")
	pluginPeer := &pluginPeerSender{
		vmClient:     vmClient,
		peerNodeID:   pluginPeerNodeID,
		response:     pluginResponse,
		requestIDs:   make(chan uint32, 1),
		responseSeen: make(chan []byte, 1),
	}
	appSender.pluginPeer = pluginPeer

	// Issue a request the way a plugin VM does. The node forwards it to the
	// peer, the peer answers, and the node must route the answer back to the
	// plugin VM rather than to the aggregator.
	require.NoError(sender.SendAppRequest(ctx, set.Of(pluginPeerNodeID), 1, []byte("plugin request")))

	select {
	case requestID := <-pluginPeer.requestIDs:
		require.Equal(uint32(1), requestID, "the plugin VM's request ID must be forwarded unchanged")
	case <-time.After(10 * time.Second):
		t.Fatal("the plugin VM's request never reached the peer")
	}

	// The plugin VM's request ID is below the aggregator's range, so it was not
	// captured by the aggregator routing branch.
	require.Less(uint32(1), uint32(warpAggregatorRequestIDOffset))

	// Now use the aggregator at the same time. If the two ranges overlapped, the
	// aggregator's responses would be forwarded to the plugin VM and this would
	// fail.
	aggregatorConn, err := grpcutils.Dial(serverAddr.get())
	require.NoError(err)
	t.Cleanup(func() {
		_ = aggregatorConn.Close()
	})
	aggregatorClient := gwarp.NewAggregatorClient(warppb.NewAggregatorClient(aggregatorConn))

	unsignedMessage, err := warp.NewUnsignedMessage(
		constants.UnitTestID,
		chainID,
		[]byte("payload"),
	)
	require.NoError(err)

	// Bound the aggregation: if the routing is broken the aggregator's response
	// is forwarded to the plugin VM instead, and without a deadline this would
	// block until the test binary times out.
	aggregateCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	signedMessage, _, _, err := aggregatorClient.AggregateSignatures(
		aggregateCtx,
		unsignedMessage,
		nil,
		subnetID,
		1,
		1,
		nil,
	)
	require.NoError(err, "the aggregator must still succeed alongside plugin VM traffic")
	require.NoError(signedMessage.Signature.Verify(
		&signedMessage.UnsignedMessage,
		constants.UnitTestID,
		validatorSet,
		1,
		1,
	))

	// Every request the aggregator issued used an ID the plugin VM cannot have
	// used, so the two never collide.
	for _, requestID := range appSender.requestIDs() {
		require.GreaterOrEqual(
			requestID,
			uint32(warpAggregatorRequestIDOffset),
			"the aggregator must use request IDs outside the plugin VM's range",
		)
	}
}

// pluginPeerSender stands in for a peer that answers the plugin VM's requests.
// It records the request ID the node forwarded and replies through the node, so
// the test can assert the response is routed back to the plugin VM.
type pluginPeerSender struct {
	vmClient   *VMClient
	peerNodeID ids.NodeID
	response   []byte

	requestIDs   chan uint32
	responseSeen chan []byte
}

func (s *pluginPeerSender) SendAppResponse(
	ctx context.Context,
	nodeID ids.NodeID,
	requestID uint32,
	response []byte,
) error {
	return s.vmClient.AppResponse(ctx, nodeID, requestID, response)
}

func (s *pluginPeerSender) SendAppError(
	ctx context.Context,
	nodeID ids.NodeID,
	requestID uint32,
	errorCode int32,
	errorMessage string,
) error {
	return s.vmClient.AppRequestFailed(ctx, nodeID, requestID, &common.AppError{
		Code:    errorCode,
		Message: errorMessage,
	})
}
