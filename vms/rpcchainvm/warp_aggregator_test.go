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
	"github.com/MetalBlockchain/metalgo/network/p2p"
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

// TestWarpAggregatorThroughVMClient verifies that a plugin VM can obtain an
// aggregate ACP-118 signature through the rpcchainvm boundary.
//
// The test drives the real [VMClient.Initialize] path, so it covers the
// aggregator server registration, the request ID offset that keeps the
// aggregator's requests disjoint from the plugin VM's, and the response
// routing that sends aggregator responses back to the aggregator rather than
// forwarding them to the plugin VM.
func TestWarpAggregatorThroughVMClient(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()

	// The subnet's only validator signs every message.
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
			return map[ids.ID]validators.WarpSet{
				subnetID: validatorSet,
			}, nil
		},
	}

	// The plugin VM side of the connection. It only needs to answer the
	// Initialize handshake; the test never builds or verifies blocks.
	lastAccepted := &snowmantest.Block{
		ParentV: ids.GenerateTestID(),
		HeightV: 1,
		BytesV:  []byte("block"),
	}
	pluginVM := &blocktest.VM{
		VM: enginetest.VM{
			InitializeF: func(
				context.Context,
				*snow.Context,
				database.Database,
				[]byte,
				[]byte,
				[]byte,
				[]*common.Fx,
				common.AppSender,
			) error {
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

	// Serve the plugin VM over an in-memory gRPC connection. The wrapper
	// records the server address handed to the plugin VM, which is where the
	// aggregator is served.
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

	// The node's AppSender. The aggregator sends its ACP-118 requests through
	// it, so route them to a peer that signs with [sk] and deliver the peer's
	// responses back to the node.
	appSender := newAggregatorAppSender(t, validatorNodeID, acp118.NewHandler(
		acceptAllVerifier{},
		warp.NewSigner(sk, constants.UnitTestID, chainID),
	))
	// The peer's responses are delivered to the node, which routes them back
	// to the aggregator.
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

	// The plugin VM reaches the aggregator through the server address it was
	// given at Initialize.
	require.NotEmpty(serverAddr.get())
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

	signedMessage, aggregatedStake, totalStake, err := aggregatorClient.AggregateSignatures(
		ctx,
		unsignedMessage,
		nil,
		subnetID,
		1,
		1,
		nil,
	)
	require.NoError(err)
	require.Equal(uint64(1), aggregatedStake.Uint64())
	require.Equal(uint64(1), totalStake.Uint64())
	require.NoError(signedMessage.Signature.Verify(
		&signedMessage.UnsignedMessage,
		constants.UnitTestID,
		validatorSet,
		1,
		1,
	))

	// The aggregator must have used request IDs outside the plugin VM's range,
	// otherwise its responses would have been forwarded to the plugin VM.
	requestIDs := appSender.requestIDs()
	require.NotEmpty(requestIDs)
	for _, requestID := range requestIDs {
		require.GreaterOrEqual(requestID, uint32(warpAggregatorRequestIDOffset))
	}
}

// aggregatorAppSender is the node's AppSender as seen by [VMClient]. It routes
// the aggregator's ACP-118 requests to a peer handler and delivers the peer's
// responses back to the node.
type aggregatorAppSender struct {
	enginetest.SenderStub

	peerNodeID ids.NodeID
	peer       *p2p.Network
	peerSender *peerAppSender

	// pluginPeer, when set, receives requests addressed to a node other than
	// [peerNodeID]. It stands in for a plugin VM's own peer so a test can drive
	// both the aggregator and the plugin VM's AppRequest path at once.
	pluginPeer *pluginPeerSender

	lock    sync.Mutex
	seenIDs []uint32
}

// peerAppSender delivers the peer's responses back to the node. The target is
// set once the node's VMClient exists.
type peerAppSender struct {
	enginetest.SenderStub

	target *VMClient
}

func (s *peerAppSender) SendAppResponse(
	ctx context.Context,
	nodeID ids.NodeID,
	requestID uint32,
	response []byte,
) error {
	return s.target.AppResponse(ctx, nodeID, requestID, response)
}

func (s *peerAppSender) SendAppError(
	ctx context.Context,
	nodeID ids.NodeID,
	requestID uint32,
	errorCode int32,
	errorMessage string,
) error {
	return s.target.AppRequestFailed(ctx, nodeID, requestID, &common.AppError{
		Code:    errorCode,
		Message: errorMessage,
	})
}

func newAggregatorAppSender(t *testing.T, peerNodeID ids.NodeID, peerHandler p2p.Handler) *aggregatorAppSender {
	peerSender := &peerAppSender{}
	peer, err := p2p.NewNetwork(
		logging.NoLog{},
		peerSender,
		prometheus.NewRegistry(),
		"",
	)
	require.NoError(t, err)
	require.NoError(t, peer.AddHandler(p2p.SignatureRequestHandlerID, peerHandler))

	return &aggregatorAppSender{
		peerNodeID: peerNodeID,
		peer:       peer,
		peerSender: peerSender,
	}
}

func (s *aggregatorAppSender) SendAppRequest(
	ctx context.Context,
	nodeIDs set.Set[ids.NodeID],
	requestID uint32,
	request []byte,
) error {
	for nodeID := range nodeIDs {
		if nodeID != s.peerNodeID {
			if s.pluginPeer != nil && nodeID == s.pluginPeer.peerNodeID {
				// A plugin VM request. Record it and answer through the node so
				// the response takes the same routing path a real peer's would.
				select {
				case s.pluginPeer.requestIDs <- requestID:
				default:
				}
				go func(nodeID ids.NodeID, requestID uint32) {
					_ = s.pluginPeer.SendAppResponse(ctx, nodeID, requestID, s.pluginPeer.response)
				}(nodeID, requestID)
			}
			continue
		}
		// Only the aggregator's own requests are recorded; a plugin VM request
		// routed through the same AppSender must not be mistaken for one.
		s.lock.Lock()
		s.seenIDs = append(s.seenIDs, requestID)
		s.lock.Unlock()

		// Deliver asynchronously: the peer's response is routed back through
		// the node, which must not block the request. The peer identifies
		// itself as [nodeID] so the aggregator can match the response to the
		// validator it asked.
		go func() {
			_ = s.peer.AppRequest(ctx, nodeID, requestID, time.Time{}, request)
		}()
	}
	return nil
}

func (s *aggregatorAppSender) requestIDs() []uint32 {
	s.lock.Lock()
	defer s.lock.Unlock()
	return append([]uint32(nil), s.seenIDs...)
}

// recordingVMServer records the server address passed to the plugin VM at
// Initialize, then delegates to the real server.
type recordingVMServer struct {
	*VMServer
	recorder *serverAddrRecorder
}

func (s *recordingVMServer) Initialize(
	ctx context.Context,
	req *vmpb.InitializeRequest,
) (*vmpb.InitializeResponse, error) {
	s.recorder.set(req.ServerAddr)
	return s.VMServer.Initialize(ctx, req)
}

// serverAddrRecorder is a concurrency-safe string holder.
type serverAddrRecorder struct {
	lock sync.Mutex
	addr string
}

func (r *serverAddrRecorder) set(addr string) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.addr = addr
}

func (r *serverAddrRecorder) get() string {
	r.lock.Lock()
	defer r.lock.Unlock()
	return r.addr
}

// acceptAllVerifier accepts every warp message, which is sufficient for tests
// that only exercise the transport.
type acceptAllVerifier struct{}

func (acceptAllVerifier) Verify(context.Context, *warp.UnsignedMessage, []byte) *common.AppError {
	return nil
}
