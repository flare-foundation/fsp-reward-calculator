package fdc

import (
	"fsp-rewards-calculator/common/params"
	"fsp-rewards-calculator/common/ty"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/flare-foundation/go-flare-common/pkg/payload"
)

func TestExtractBitVotesSelectsMessage(t *testing.T) {
	params.InitNetwork("coston")
	round := ty.RoundId(1000)
	from := common.HexToAddress("0x01")
	message := func(txIndex uint64, round ty.RoundId, data ...byte) payload.Message {
		return payload.Message{
			From:             from,
			ProtocolID:       ProtocolId,
			VotingRound:      uint32(round),
			Timestamp:        params.Net.Epoch.VotingRoundStartSec(1001),
			BlockNumber:      1,
			TransactionIndex: txIndex,
			Payload:          data,
		}
	}

	tests := []struct {
		name     string
		messages []payload.Message
		want     int64
	}{
		{"last transaction", []payload.Message{message(0, round, 0, 1, 1), message(1, round, 0, 1, 2)}, 2},
		{"first message of a transaction", []payload.Message{message(0, round, 0, 1, 1), message(0, round, 0, 1, 2)}, 1},
		{"first message is for another round", []payload.Message{message(0, round-1, 0, 1, 1), message(0, round, 0, 1, 2)}, 1},
		{"no message for the round in the last transaction", []payload.Message{message(0, round, 0, 1, 1), message(1, round-1, 0, 1, 2)}, 1},
		{"empty payload", []payload.Message{message(0, round, 0, 1, 1), message(1, round)}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExtractBitVotes(tt.messages)[round][ty.VoterSubmit(from)]
			if got == nil || got.Int64() != tt.want {
				t.Errorf("got %v, want %d", got, tt.want)
			}
		})
	}
}
