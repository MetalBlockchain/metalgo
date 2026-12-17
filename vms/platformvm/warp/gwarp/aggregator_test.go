// Copyright (C) 2019, Ava Labs, Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package gwarp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/MetalBlockchain/metalgo/ids"
	"github.com/MetalBlockchain/metalgo/network/p2p"
	"github.com/MetalBlockchain/metalgo/network/p2p/acp118"
	"github.com/MetalBlockchain/metalgo/network/p2p/p2ptest"
	"github.com/MetalBlockchain/metalgo/snow/engine/common"
	"github.com/MetalBlockchain/metalgo/snow/validators"
	"github.com/MetalBlockchain/metalgo/snow/validators/validatorstest"
	"github.com/MetalBlockchain/metalgo/utils/constants"
	"github.com/MetalBlockchain/metalgo/utils/crypto/bls"
	"github.com/MetalBlockchain/metalgo/utils/crypto/bls/signer/localsigner"
	"github.com/MetalBlockchain/metalgo/utils/logging"
	"github.com/MetalBlockchain/metalgo/vms/platformvm/warp"
	"github.com/MetalBlockchain/metalgo/vms/rpcchainvm/grpcutils"

	pb "github.com/MetalBlockchain/metalgo/proto/pb/warp"
)

// TestAggregateSignaturesRoundTrip verifies that a plugin VM can request an
// aggregate ACP-118 signature over an unsigned warp message through the
// aggregator gRPC service, and that the returned message verifies against the
// subnet's canonical validator set.
func TestAggregateSignaturesRoundTrip(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()

	// Build a single-validator subnet whose validator signs every message.
	sk, err := localsigner.New()
	require.NoError(err)
	pk := sk.PublicKey()

	nodeID := ids.GenerateTestNodeID()
	subnetID := ids.GenerateTestID()
	chainID := ids.GenerateTestID()

	validatorSet := validators.WarpSet{
		Validators: []*validators.Warp{
			{
				PublicKey:      pk,
				PublicKeyBytes: bls.PublicKeyToUncompressedBytes(pk),
				Weight:         1,
				NodeIDs:        []ids.NodeID{nodeID},
			},
		},
		TotalWeight: 1,
	}

	validatorState := &validatorstest.State{
		GetCurrentHeightF: func(context.Context) (uint64, error) {
			return 1, nil
		},
		GetWarpValidatorSetsF: func(context.Context, uint64) (map[ids.ID]validators.WarpSet, error) {
			return map[ids.ID]validators.WarpSet{
				subnetID: validatorSet,
			}, nil
		},
	}

	// The aggregator requests signatures from the subnet's validators over
	// ACP-118. Wire a client whose only peer is a handler that signs with [sk].
	client := p2ptest.NewClientWithPeers(
		t,
		ctx,
		ids.EmptyNodeID,
		p2p.NoOpHandler{},
		map[ids.NodeID]p2p.Handler{
			nodeID: acp118.NewHandler(
				acceptAllVerifier{},
				warp.NewSigner(sk, constants.UnitTestID, chainID),
			),
		},
	)

	listener, err := grpcutils.NewListener()
	require.NoError(err)
	serverCloser := grpcutils.ServerCloser{}

	server := grpcutils.NewServer()
	pb.RegisterAggregatorServer(server, NewAggregatorServer(
		validatorState,
		acp118.NewSignatureAggregator(logging.NoLog{}, client),
	))
	serverCloser.Add(server)

	go grpcutils.Serve(listener, server)

	conn, err := grpcutils.Dial(listener.Addr().String())
	require.NoError(err)

	t.Cleanup(func() {
		serverCloser.Stop()
		_ = conn.Close()
		_ = listener.Close()
	})

	aggregatorClient := NewAggregatorClient(pb.NewAggregatorClient(conn))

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

	// The aggregate signature must verify against the canonical validator set.
	require.NoError(signedMessage.Signature.Verify(
		&signedMessage.UnsignedMessage,
		constants.UnitTestID,
		validatorSet,
		1,
		1,
	))
}

// TestAggregateSignaturesUnknownSubnet verifies that requesting signatures for
// a subnet the node does not know about fails rather than returning an empty
// signature.
func TestAggregateSignaturesUnknownSubnet(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()

	validatorState := &validatorstest.State{
		GetCurrentHeightF: func(context.Context) (uint64, error) {
			return 1, nil
		},
		GetWarpValidatorSetsF: func(context.Context, uint64) (map[ids.ID]validators.WarpSet, error) {
			return map[ids.ID]validators.WarpSet{}, nil
		},
	}

	server := NewAggregatorServer(
		validatorState,
		acp118.NewSignatureAggregator(logging.NoLog{}, nil),
	)

	unknownSubnetID := ids.GenerateTestID()
	unsignedMessage, err := warp.NewUnsignedMessage(
		constants.UnitTestID,
		ids.GenerateTestID(),
		[]byte("payload"),
	)
	require.NoError(err)

	_, err = server.AggregateSignatures(ctx, &pb.AggregateSignaturesRequest{
		NetworkId:     unsignedMessage.NetworkID,
		SourceChainId: unsignedMessage.SourceChainID[:],
		Payload:       unsignedMessage.Payload,
		SubnetId:      unknownSubnetID[:],
		QuorumNum:     1,
		QuorumDen:     1,
	})
	require.ErrorIs(err, errCannotRetrieveValidatorSet)
}

// acceptAllVerifier accepts every warp message, which is sufficient for tests
// that only exercise the transport.
type acceptAllVerifier struct{}

func (acceptAllVerifier) Verify(context.Context, *warp.UnsignedMessage, []byte) *common.AppError {
	return nil
}

// TestAggregateSignaturesPinnedHeight verifies that a caller-supplied P-chain
// height is used instead of the node's current height.
func TestAggregateSignaturesPinnedHeight(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()

	const pinnedHeight = 42

	validatorState := &validatorstest.State{
		GetCurrentHeightF: func(context.Context) (uint64, error) {
			return 1, nil
		},
		GetWarpValidatorSetsF: func(_ context.Context, height uint64) (map[ids.ID]validators.WarpSet, error) {
			require.Equal(uint64(pinnedHeight), height)
			return map[ids.ID]validators.WarpSet{}, nil
		},
	}

	server := NewAggregatorServer(
		validatorState,
		acp118.NewSignatureAggregator(logging.NoLog{}, nil),
	)

	unsignedMessage, err := warp.NewUnsignedMessage(
		constants.UnitTestID,
		ids.GenerateTestID(),
		[]byte("payload"),
	)
	require.NoError(err)

	unknownSubnetID := ids.GenerateTestID()
	height := uint64(pinnedHeight)
	_, err = server.AggregateSignatures(ctx, &pb.AggregateSignaturesRequest{
		NetworkId:     unsignedMessage.NetworkID,
		SourceChainId: unsignedMessage.SourceChainID[:],
		Payload:       unsignedMessage.Payload,
		SubnetId:      unknownSubnetID[:],
		QuorumNum:     1,
		QuorumDen:     1,
		PChainHeight:  &height,
	})
	require.ErrorIs(err, errCannotRetrieveValidatorSet)
}

// TestAggregateSignaturesRejectsInvalidQuorum verifies that a quorum of 0/den
// (satisfied by an empty signature) or num > den (unsatisfiable) is rejected
// before any signature requests are sent.
func TestAggregateSignaturesRejectsInvalidQuorum(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()

	validatorState := &validatorstest.State{
		GetCurrentHeightF: func(context.Context) (uint64, error) {
			return 1, nil
		},
		GetWarpValidatorSetsF: func(context.Context, uint64) (map[ids.ID]validators.WarpSet, error) {
			return map[ids.ID]validators.WarpSet{}, nil
		},
	}

	server := NewAggregatorServer(
		validatorState,
		acp118.NewSignatureAggregator(logging.NoLog{}, nil),
	)

	unsignedMessage, err := warp.NewUnsignedMessage(
		constants.UnitTestID,
		ids.GenerateTestID(),
		[]byte("payload"),
	)
	require.NoError(err)

	for _, quorum := range []struct {
		name     string
		num, den uint64
	}{
		{name: "zero numerator", num: 0, den: 100},
		{name: "zero denominator", num: 67, den: 0},
		{name: "numerator above denominator", num: 101, den: 100},
	} {
		t.Run(quorum.name, func(t *testing.T) {
			subnetID := ids.GenerateTestID()
			_, err := server.AggregateSignatures(ctx, &pb.AggregateSignaturesRequest{
				NetworkId:     unsignedMessage.NetworkID,
				SourceChainId: unsignedMessage.SourceChainID[:],
				Payload:       unsignedMessage.Payload,
				SubnetId:      subnetID[:],
				QuorumNum:     quorum.num,
				QuorumDen:     quorum.den,
			})
			require.ErrorIs(err, errInvalidQuorum)
		})
	}
}

// TestAggregateSignaturesRejectsInsufficientStake verifies that a cancelled
// context, which makes the aggregator return whatever partial progress it has,
// is reported as an error rather than a signed message.
func TestAggregateSignaturesRejectsInsufficientStake(t *testing.T) {
	require := require.New(t)

	sk, err := localsigner.New()
	require.NoError(err)
	pk := sk.PublicKey()

	nodeID := ids.GenerateTestNodeID()
	subnetID := ids.GenerateTestID()
	chainID := ids.GenerateTestID()

	validatorSet := validators.WarpSet{
		Validators: []*validators.Warp{
			{
				PublicKey:      pk,
				PublicKeyBytes: bls.PublicKeyToUncompressedBytes(pk),
				Weight:         1,
				NodeIDs:        []ids.NodeID{nodeID},
			},
		},
		TotalWeight: 1,
	}

	validatorState := &validatorstest.State{
		GetCurrentHeightF: func(context.Context) (uint64, error) {
			return 1, nil
		},
		GetWarpValidatorSetsF: func(context.Context, uint64) (map[ids.ID]validators.WarpSet, error) {
			return map[ids.ID]validators.WarpSet{subnetID: validatorSet}, nil
		},
	}

	// A peer that never answers, so the aggregator makes no progress.
	client := p2ptest.NewClientWithPeers(
		t,
		t.Context(),
		ids.EmptyNodeID,
		p2p.NoOpHandler{},
		map[ids.NodeID]p2p.Handler{
			nodeID: p2p.NoOpHandler{},
		},
	)

	server := NewAggregatorServer(
		validatorState,
		acp118.NewSignatureAggregator(logging.NoLog{}, client),
	)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	unsignedMessage, err := warp.NewUnsignedMessage(
		constants.UnitTestID,
		chainID,
		[]byte("payload"),
	)
	require.NoError(err)

	_, err = server.AggregateSignatures(ctx, &pb.AggregateSignaturesRequest{
		NetworkId:     unsignedMessage.NetworkID,
		SourceChainId: unsignedMessage.SourceChainID[:],
		Payload:       unsignedMessage.Payload,
		SubnetId:      subnetID[:],
		QuorumNum:     1,
		QuorumDen:     1,
	})
	require.ErrorIs(err, errInsufficientStake)
}
