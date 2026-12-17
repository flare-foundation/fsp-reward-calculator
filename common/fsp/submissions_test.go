package fsp

import (
	"testing"

	"github.com/flare-foundation/go-flare-common/pkg/database"
	"github.com/flare-foundation/go-flare-common/pkg/payload"
)

func TestExtractMessages(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string // payloads, nil when the transaction is rejected
	}{
		{"empty payload", "00000000" + "64000000010000", []string{""}},
		{"duplicate protocol", "00000000" + "64000000010001aa" + "64000000010001bb", []string{"\xaa", "\xbb"}},
		{"truncated header", "00000000" + "640000000100", nil},
		{"truncated payload", "00000000" + "64000000010002aa", nil},
		{"length 65528", "00000000" + "6400000001fff8", nil},
		{"length 65529", "00000000" + "6400000001fff9", nil},
		{"length 65535", "00000000" + "6400000001ffff", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			messages, err := extractMessages(&database.Transaction{Input: tt.input})
			if (err != nil) != (tt.want == nil) {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(messages) != len(tt.want) {
				t.Fatalf("got %d messages, want %d", len(messages), len(tt.want))
			}
			for i, message := range messages {
				if message.ProtocolID != 100 || message.VotingRound != 1 || string(message.Payload) != tt.want[i] {
					t.Errorf("unexpected message %d: %+v", i, message)
				}
			}
		})
	}
}

func TestDecodeSignature(t *testing.T) {
	// type0 is a type 0 signature by protocol 100 for the given round, with the given random quality score.
	type0 := func(round, random byte) []byte {
		p := make([]byte, 1+protocolMerkleRootBytes+signatureBytes)
		p[1], p[5], p[6] = 100, round, random
		return p
	}
	unknown := type0(1, 0)
	unknown[0] = 2

	tests := []struct {
		name    string
		payload []byte
		valid   bool
	}{
		{"type 0", type0(1, 1), true},
		{"type 0 for another round", type0(2, 1), false},
		{"type 0 with invalid random quality score", type0(1, 2), false},
		{"type 1", append([]byte{1}, make([]byte, signatureBytes)...), true},
		{"type 1 too short", append([]byte{1}, make([]byte, signatureBytes-1)...), false},
		{"unknown type", unknown, false},
		{"empty", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeSignature(payload.Message{ProtocolID: 100, VotingRound: 1, Payload: tt.payload})
			if (err == nil) != tt.valid {
				t.Errorf("unexpected result: %v", err)
			}
		})
	}
}
