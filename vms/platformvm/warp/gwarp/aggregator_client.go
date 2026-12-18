// Copyright (C) 2019, Ava Labs, Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package gwarp

import (
	"context"
	"fmt"
	"math/big"

	"github.com/MetalBlockchain/metalgo/ids"
	"github.com/MetalBlockchain/metalgo/vms/platformvm/warp"

	pb "github.com/MetalBlockchain/metalgo/proto/pb/warp"
)

// AggregatorClient is the client side of the [pb.Aggregator] service. It is
// used by a plugin VM to request an aggregate ACP-118 signature from the
// validators of a subnet.
type AggregatorClient struct {
	client pb.AggregatorClient
}

func NewAggregatorClient(client pb.AggregatorClient) *AggregatorClient {
	return &AggregatorClient{client: client}
}

// AggregateSignatures requests signatures from the validators of [subnetID]
// until [quorumNum]/[quorumDen] of the stake has signed [unsignedMessage], and
// returns the resulting signed message along with the aggregated and total
// stake.
func (c *AggregatorClient) AggregateSignatures(
	ctx context.Context,
	unsignedMessage *warp.UnsignedMessage,
	justification []byte,
	subnetID ids.ID,
	quorumNum uint64,
	quorumDen uint64,
	pChainHeight *uint64,
) (*warp.Message, *big.Int, *big.Int, error) {
	resp, err := c.client.AggregateSignatures(ctx, &pb.AggregateSignaturesRequest{
		NetworkId:     unsignedMessage.NetworkID,
		SourceChainId: unsignedMessage.SourceChainID[:],
		Payload:       unsignedMessage.Payload,
		Justification: justification,
		SubnetId:      subnetID[:],
		QuorumNum:     quorumNum,
		QuorumDen:     quorumDen,
		PChainHeight:  pChainHeight,
	})
	if err != nil {
		return nil, nil, nil, err
	}

	signedMessage, err := warp.ParseMessage(resp.SignedMessage)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to parse signed message: %w", err)
	}

	return signedMessage,
		new(big.Int).SetBytes(resp.AggregatedStake),
		new(big.Int).SetBytes(resp.TotalStake),
		nil
}
