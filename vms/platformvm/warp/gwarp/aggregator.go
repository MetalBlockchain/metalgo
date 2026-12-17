// Copyright (C) 2019, Ava Labs, Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package gwarp

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/MetalBlockchain/metalgo/ids"
	"github.com/MetalBlockchain/metalgo/network/p2p/acp118"
	"github.com/MetalBlockchain/metalgo/snow/validators"
	"github.com/MetalBlockchain/metalgo/vms/platformvm/warp"

	pb "github.com/MetalBlockchain/metalgo/proto/pb/warp"
)

var (
	errNoValidators               = errors.New("cannot aggregate signatures from subnet with no validators")
	errCannotRetrieveValidatorSet = errors.New("cannot retrieve validator set")
	errInvalidQuorum              = errors.New("invalid quorum")
	errInsufficientStake          = errors.New("aggregated stake did not reach the requested quorum")
)

// AggregatorServer implements the [pb.AggregatorServer] interface. It lets a
// plugin VM request an aggregate ACP-118 signature over an unsigned warp
// message from the validators of a subnet.
//
// The node owns the peer-to-peer network, so the VM does not need to speak
// ACP-118 itself. This is the boundary L1 VMs use to obtain the quorum-signed
// messages required by L1 validator registration and weight updates.
type AggregatorServer struct {
	pb.UnsafeAggregatorServer

	validatorState      validators.State
	signatureAggregator *acp118.SignatureAggregator
}

func NewAggregatorServer(
	validatorState validators.State,
	signatureAggregator *acp118.SignatureAggregator,
) *AggregatorServer {
	return &AggregatorServer{
		validatorState:      validatorState,
		signatureAggregator: signatureAggregator,
	}
}

func (s *AggregatorServer) AggregateSignatures(
	ctx context.Context,
	req *pb.AggregateSignaturesRequest,
) (*pb.AggregateSignaturesResponse, error) {
	sourceChainID, err := ids.ToID(req.SourceChainId)
	if err != nil {
		return nil, fmt.Errorf("failed to parse source chain ID: %w", err)
	}
	subnetID, err := ids.ToID(req.SubnetId)
	if err != nil {
		return nil, fmt.Errorf("failed to parse subnet ID: %w", err)
	}
	// A quorum of 0/den would be satisfied by an empty signature, and a
	// numerator above the denominator is unsatisfiable. Reject both rather than
	// returning a message that does not carry the requested stake.
	if req.QuorumDen == 0 || req.QuorumNum == 0 || req.QuorumNum > req.QuorumDen {
		return nil, fmt.Errorf("%w: %d/%d", errInvalidQuorum, req.QuorumNum, req.QuorumDen)
	}

	unsignedMessage, err := warp.NewUnsignedMessage(
		req.NetworkId,
		sourceChainID,
		req.Payload,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create unsigned message: %w", err)
	}

	pChainHeight := req.GetPChainHeight()
	if req.PChainHeight == nil {
		pChainHeight, err = s.validatorState.GetCurrentHeight(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get current P-chain height: %w", err)
		}
	}

	validatorSets, err := s.validatorState.GetWarpValidatorSets(ctx, pChainHeight)
	if err != nil {
		return nil, fmt.Errorf("failed to get validator sets: %w", err)
	}
	validatorSet, ok := validatorSets[subnetID]
	if !ok {
		return nil, fmt.Errorf("%w: %s source subnet not found", errCannotRetrieveValidatorSet, subnetID)
	}
	if len(validatorSet.Validators) == 0 {
		return nil, fmt.Errorf("%w (SubnetID: %s, Height: %d)", errNoValidators, subnetID, pChainHeight)
	}

	// Start from an empty signature so the aggregator requests signatures from
	// every validator in the set.
	warpMessage := &warp.Message{
		UnsignedMessage: *unsignedMessage,
		Signature:       &warp.BitSetSignature{},
	}
	signedMessage, aggregatedStake, totalStake, err := s.signatureAggregator.AggregateSignatures(
		ctx,
		warpMessage,
		req.Justification,
		validatorSet.Validators,
		req.QuorumNum,
		req.QuorumDen,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate signatures: %w", err)
	}

	// AggregateSignatures returns whatever progress it made when the context is
	// cancelled, so a nil error does not imply the quorum was reached. Check the
	// returned stake against the requested threshold before handing the message
	// to the caller.
	minStake := new(big.Int).Mul(totalStake, new(big.Int).SetUint64(req.QuorumNum))
	minStake.Div(minStake, new(big.Int).SetUint64(req.QuorumDen))
	if aggregatedStake.Cmp(minStake) < 0 {
		return nil, fmt.Errorf(
			"%w: got %s of %s stake, need %s",
			errInsufficientStake,
			aggregatedStake,
			totalStake,
			minStake,
		)
	}

	return &pb.AggregateSignaturesResponse{
		SignedMessage:   signedMessage.Bytes(),
		AggregatedStake: bigIntToBytes(aggregatedStake),
		TotalStake:      bigIntToBytes(totalStake),
	}, nil
}

// bigIntToBytes encodes a big.Int as a big-endian byte slice. A nil value is
// encoded as an empty slice.
func bigIntToBytes(v *big.Int) []byte {
	if v == nil {
		return nil
	}
	return v.Bytes()
}
