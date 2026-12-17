package fdc

import (
	"fsp-rewards-calculator/common/fsp"
	"fsp-rewards-calculator/common/params"
	"fsp-rewards-calculator/common/ty"
	"fsp-rewards-calculator/logger"
	"math/big"

	"github.com/flare-foundation/go-flare-common/pkg/payload"
	"github.com/pkg/errors"
)

// ExtractBitVotes returns the bitvote of each submit address by round. As in the TS implementation, the last
// transaction with a message for the round counts, and the bitvote is the first FDC message in it.
func ExtractBitVotes(messages []payload.Message) map[ty.RoundId]map[ty.VoterSubmit]*big.Int {
	var bitVotesByRound = map[ty.RoundId]map[ty.VoterSubmit]*big.Int{}
	var first payload.Message // first FDC message of the current transaction
	for i, msg := range messages {
		if i == 0 || msg.BlockNumber != first.BlockNumber || msg.TransactionIndex != first.TransactionIndex {
			first = msg
		}
		if msg.ProtocolID != ProtocolId {
			logger.Fatal("message protocol %d does not match expected protocol %d - likely an issue with submission retrieval")
		}

		round := ty.RoundId(msg.VotingRound)
		submitEpoch := params.Net.Epoch.VotingEpochForTimeSec(msg.Timestamp)
		expectedRound := ty.RoundId(submitEpoch - 1)
		if round != expectedRound {
			logger.Debug("bitvote round %d does not match expected round %d, skipping", round, expectedRound)
			continue
		}

		if msg.Timestamp > params.Net.Epoch.RevealDeadlineSec(submitEpoch) {
			logger.Debug("bitvote from %s too late", msg.From)
			continue
		}

		if _, ok := bitVotesByRound[round]; !ok {
			bitVotesByRound[round] = map[ty.VoterSubmit]*big.Int{}
		}

		bitVote, err := DecodeBitVote(first.Payload)
		if err != nil {
			// The TS implementation reads a bitvote without the two length bytes as confirming nothing.
			logger.Debug("error parsing bitVote from %s, using an empty one: %s", msg.From.String(), err)
			bitVote = new(big.Int)
		}
		bitVotesByRound[round][ty.VoterSubmit(msg.From)] = bitVote
	}

	return bitVotesByRound
}

func DecodeBitVote(bytes []byte) (*big.Int, error) {
	if len(bytes) < 2 {
		return nil, errors.New("bitVote too short")
	}

	bitVector := new(big.Int).SetBytes(bytes[2:])

	// TODO: should we check the length of the bitVector? TS impl doesn't
	//lengthBytes := bytes[0:2]
	//length := binary.BigEndian.Uint16(lengthBytes)
	//if bitVector.BitLen() > int(length) {
	//	return nil, errors.New("bitvote length does not match bitvector")
	//}
	return bitVector, nil
}

func ExtractFdcSignatures(messages []payload.Message) map[ty.RoundId][]*SignatureSubmission {
	var signaturesByRound = map[ty.RoundId][]*SignatureSubmission{}
	for _, msg := range messages {
		if msg.ProtocolID != ProtocolId {
			logger.Fatal("message protocol %d does not match expected protocol %d - likely an issue with submission retrieval")
		}

		round := ty.RoundId(msg.VotingRound)
		submitEpoch := params.Net.Epoch.VotingEpochForTimeSec(msg.Timestamp)
		expectedRound := ty.RoundId(submitEpoch - 1)
		if round != expectedRound {
			logger.Debug("Signature round %d does not match expected round %d, skipping", round, expectedRound)
			continue
		}

		signature, err := fsp.DecodeSignature(msg)
		if err != nil {
			logger.Debug("error parsing Signature, skipping: %s", err)
			continue
		}

		if _, ok := signaturesByRound[round]; !ok {
			signaturesByRound[round] = []*SignatureSubmission{}
		}

		signaturesByRound[round] = append(signaturesByRound[round], &SignatureSubmission{
			Signature: signature,
			Info: fsp.TxInfo{
				From:         msg.From,
				TimestampSec: msg.Timestamp,
				Reverted:     false,
			},
		})
	}

	return signaturesByRound
}
