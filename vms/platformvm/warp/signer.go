// Copyright (C) 2019, Ava Labs, Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package warp

import (
	"context"
	"errors"
	"math/big"

	"github.com/MetalBlockchain/metalgo/ids"
	"github.com/MetalBlockchain/metalgo/utils/crypto/bls"
)

var (
	_ Signer = (*signer)(nil)

	ErrWrongSourceChainID = errors.New("wrong SourceChainID")
	ErrWrongNetworkID     = errors.New("wrong networkID")
)

type Signer interface {
	// Returns this node's BLS signature over an unsigned message. If the caller
	// does not have the authority to sign the message, an error will be
	// returned.
	//
	// Assumes the unsigned message is correctly initialized.
	Sign(msg *UnsignedMessage) ([]byte, error)
}

// Aggregator collects signatures from the validators of a subnet and returns a
// single aggregate signature over an unsigned message.
//
// This is the boundary a VM uses to obtain the quorum-signed message required
// by L1 validator registration and weight updates. The node performs the
// peer-to-peer signature requests on the VM's behalf.
type Aggregator interface {
	// AggregateSignatures requests signatures from the validators of
	// [subnetID] until [quorumNum]/[quorumDen] of the stake has signed
	// [msg], and returns the signed message along with the aggregated and
	// total stake.
	//
	// If [pChainHeight] is nil, the node's current P-chain height is used.
	// Callers that need deterministic results should set it.
	//
	// Assumes the unsigned message is correctly initialized.
	AggregateSignatures(
		ctx context.Context,
		msg *UnsignedMessage,
		justification []byte,
		subnetID ids.ID,
		quorumNum uint64,
		quorumDen uint64,
		pChainHeight *uint64,
	) (*Message, *big.Int, *big.Int, error)
}

func NewSigner(sk bls.Signer, networkID uint32, chainID ids.ID) Signer {
	return &signer{
		sk:        sk,
		networkID: networkID,
		chainID:   chainID,
	}
}

type signer struct {
	sk        bls.Signer
	networkID uint32
	chainID   ids.ID
}

func (s *signer) Sign(msg *UnsignedMessage) ([]byte, error) {
	if msg.SourceChainID != s.chainID {
		return nil, ErrWrongSourceChainID
	}
	if msg.NetworkID != s.networkID {
		return nil, ErrWrongNetworkID
	}

	msgBytes := msg.Bytes()
	sig, err := s.sk.Sign(msgBytes)
	if err != nil {
		return nil, err
	}
	return bls.SignatureToBytes(sig), nil
}
