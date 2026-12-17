package rewards

import (
	"bytes"
	"fmt"
	common2 "fsp-rewards-calculator/common"
	"fsp-rewards-calculator/common/fdc"
	"fsp-rewards-calculator/common/ftso"
	"fsp-rewards-calculator/common/params"
	"fsp-rewards-calculator/common/ty"
	claim "fsp-rewards-calculator/ty"
	"maps"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/flare-foundation/go-flare-common/pkg/voters"
)

type claimKey struct {
	beneficiary common.Address
	claimType   int
}

type claimAmounts map[claimKey]int64

func (c claimAmounts) direct(beneficiary common.Address, amount int64) {
	c[claimKey{beneficiary, int(claim.Direct)}] += amount
}

func (c claimAmounts) burn(amount int64) {
	c.direct(params.Net.Ftso.BurnAddress, amount)
}

// delegated adds a reward that goes to the voter's fee and its delegators.
func (c claimAmounts) delegated(v synthVoter, amount int64) {
	fee := amount * synthFeeBips / totalBips
	c[claimKey{v.identity, int(claim.Fee)}] += fee
	c[claimKey{v.delegation, int(claim.WNat)}] += amount - fee
}

// split adds a reward that is shared between delegators and stakers by weight.
func (c claimAmounts) split(v synthVoter, amount int64) {
	if len(v.nodeIds) == 0 {
		c.delegated(v, amount)
		return
	}
	staked := amount * synthStake / (synthDelegation + synthStake)
	fee := staked * synthFeeBips / totalBips
	c.delegated(v, amount-staked)
	c[claimKey{v.identity, int(claim.Fee)}] += fee
	c[claimKey{v.nodeIds[0], int(claim.Mirror)}] += staked - fee
}

func (c claimAmounts) penalise(v synthVoter, amount int64) {
	c.split(v, -amount)
	c.burn(amount)
}

// What each of the six voters earns in a round without incidents.
const (
	medianShare      = 4000 // 80% of 30000
	signingShare     = 500  // 10% of 30000
	fastUpdateShare  = 500
	fdcShare         = 4500 // 90% of 27000 + 3000
	ftsoFinalization = 3000
	fdcFinalization  = 3000
	penalty          = 150000 // 30 times the voter's share of 30000
)

// TestCalculateSyntheticEpoch changes one thing in an epoch without incidents and checks every claim.
func TestCalculateSyntheticEpoch(t *testing.T) {
	var (
		submit1    = common2.FunctionSignatures.Submit1
		submit2    = common2.FunctionSignatures.Submit2
		signatures = common2.FunctionSignatures.SubmitSignatures
		relayCall  = common2.FunctionSignatures.Relay
	)

	noFinalization := func(e *syntheticEpoch, want claimAmounts) {
		for _, v := range e.voters {
			want.split(v, -signingShare-fdcShare)
		}
		want.direct(synthFinalizer, -ftsoFinalization-fdcFinalization)
		want.burn(synthVoters*(signingShare+fdcShare) + ftsoFinalization + fdcFinalization)
	}

	// The changes apply to one round and, where a voter is involved, to the first voter.
	tests := []struct {
		name   string
		change func(e *syntheticEpoch, v synthVoter, round ty.RoundId)
		want   func(e *syntheticEpoch, want claimAmounts) // nil if the claims stay the same
	}{
		{
			name:   "no incidents",
			change: func(*syntheticEpoch, synthVoter, ty.RoundId) {},
		},
		{
			name: "malformed submissions are ignored",
			change: func(e *syntheticEpoch, v synthVoter, round ty.RoundId) {
				for _, call := range []struct {
					selector  [4]byte
					from      common.Address
					timestamp uint64
				}{
					{submit1, v.submit, secondOf(round, 60)},
					{submit2, v.submit, secondOf(round+1, 30)},
					{signatures, v.submitSignatures, secondOf(round+1, 55)},
				} {
					for _, calldata := range [][]byte{
						nil,
						{ftso.ProtocolId, 0, 0},
						message(ftso.ProtocolId, round, nil),
						message(ftso.ProtocolId, round, []byte{2, 3}),
						message(ftso.ProtocolId, round, bytes.Repeat([]byte{0xff}, 65529)),
						message(ftso.ProtocolId, round, bytes.Repeat([]byte{0xff}, 65535)),
						messageHeader(ftso.ProtocolId, round, 1),
						messageHeader(ftso.ProtocolId, round, 65529),
						messageHeader(ftso.ProtocolId, round, 65535),
						message(7, round, []byte("unknown protocol")),
					} {
						e.addTx(call.selector, call.from, call.timestamp, calldata)
					}
				}
			},
		},
		{
			name: "unregistered sender is ignored",
			change: func(e *syntheticEpoch, _ synthVoter, round ty.RoundId) {
				stranger := newSynthVoter(synthVoters)
				e.addTx(submit1, stranger.submit, secondOf(round, 60), message(ftso.ProtocolId, round, commitment(stranger, 0, round)))
				e.addTx(submit2, stranger.submit, secondOf(round+1, 30), message(fdc.ProtocolId, round, bitVote))
				e.addTx(signatures, stranger.submitSignatures, secondOf(round+1, 55),
					message(ftso.ProtocolId, round, signaturePayload(stranger, merkleRoot(ftso.ProtocolId, round), nil)))
			},
		},
		{
			name: "last of repeated messages in a transaction counts",
			change: func(e *syntheticEpoch, v synthVoter, round ty.RoundId) {
				e.setTx(submit1, round, 0, v.submit, secondOf(round, commitOffset),
					message(ftso.ProtocolId, round, crypto.Keccak256([]byte("another commit"))),
					message(ftso.ProtocolId, round, commitment(v, 0, round)))
			},
		},
		{
			name: "missed reveal",
			change: func(e *syntheticEpoch, v synthVoter, round ty.RoundId) {
				e.setTx(submit2, round, 0, v.submit, secondOf(round+1, revealOffset), message(fdc.ProtocolId, round, bitVote))
			},
			want: func(e *syntheticEpoch, want claimAmounts) {
				// The others share the median reward. Only voters with a median reward get one for signing.
				want.delegated(e.voters[0], -medianShare)
				want.split(e.voters[0], -signingShare)
				want.burn(signingShare)
				for _, v := range e.voters[1:] {
					want.delegated(v, medianShare/5)
				}
				want.penalise(e.voters[0], penalty)
			},
		},
		{
			name: "late signatures",
			change: func(e *syntheticEpoch, _ synthVoter, round ty.RoundId) {
				e.txs[synthTxKey{signatures, round, 0}].Timestamp = secondOf(round+1, finalizationOffset+1)
			},
			want: func(e *syntheticEpoch, want claimAmounts) {
				// The others share the FTSO signing reward, while the FDC one is burned.
				want.split(e.voters[0], -signingShare-fdcShare)
				for _, v := range e.voters[1:] {
					want.split(v, signingShare/5)
				}
				want.burn(fdcShare)
			},
		},
		{
			name: "signatures for two roots",
			change: func(e *syntheticEpoch, v synthVoter, round ty.RoundId) {
				e.addTx(signatures, v.submitSignatures, secondOf(round+1, signatureOffset+1),
					message(ftso.ProtocolId, round, signaturePayload(v, merkleRoot(ftso.ProtocolId, round+1), nil)),
					message(fdc.ProtocolId, round, signaturePayload(v, merkleRoot(fdc.ProtocolId, round+1), bitVote)))
			},
			want: func(e *syntheticEpoch, want claimAmounts) {
				want.split(e.voters[0], -signingShare)
				for _, v := range e.voters[1:] {
					want.split(v, signingShare/5)
				}
				want.penalise(e.voters[0], 2*penalty)
			},
		},
		{
			name: "later empty bitvote replaces the first",
			change: func(e *syntheticEpoch, v synthVoter, round ty.RoundId) {
				e.addTx(submit2, v.submit, secondOf(round+1, 30), message(fdc.ProtocolId, round, nil))
			},
			want: func(e *syntheticEpoch, want claimAmounts) {
				// A signer whose bitvote does not cover the consensus loses 20%.
				want.split(e.voters[0], -fdcShare/5)
				want.burn(fdcShare / 5)
			},
		},
		{
			name: "no finalization",
			change: func(e *syntheticEpoch, _ synthVoter, round ty.RoundId) {
				delete(e.txs, synthTxKey{relayCall, round, ftso.ProtocolId})
				delete(e.txs, synthTxKey{relayCall, round, fdc.ProtocolId})
			},
			want: noFinalization,
		},
		{
			name: "reverted finalization",
			change: func(e *syntheticEpoch, _ synthVoter, round ty.RoundId) {
				e.txs[synthTxKey{relayCall, round, ftso.ProtocolId}].Status = 0
				e.txs[synthTxKey{relayCall, round, fdc.ProtocolId}].Status = 0
			},
			want: noFinalization,
		},
		{
			name: "finalization by the selected voter in the grace period",
			change: func(e *syntheticEpoch, v synthVoter, _ ty.RoundId) {
				round := e.roundWithFinalizer(v)
				tx := e.txs[synthTxKey{relayCall, round, ftso.ProtocolId}]
				tx.FromAddress = common.Bytes2Hex(v.signing[:])
				tx.Timestamp = secondOf(round+1, graceFinalOffset)
			},
			want: func(e *syntheticEpoch, want claimAmounts) {
				want.direct(synthFinalizer, -ftsoFinalization)
				want.split(e.voters[0], ftsoFinalization)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			e := newSyntheticEpoch(t)
			test.change(e, e.voters[0], e.start+100)

			rounds := int64(e.end - e.start + 1)
			want := claimAmounts{}
			for _, v := range e.voters {
				want.delegated(v, rounds*(medianShare+fastUpdateShare))
				want.split(v, rounds*(signingShare+fdcShare))
			}
			want.direct(synthFinalizer, rounds*(ftsoFinalization+fdcFinalization))
			if test.want != nil {
				test.want(e, want)
			}

			got := e.calculate()
			e.compare(got, want)

			total := int64(0)
			for _, amount := range got {
				total += amount
			}
			if offered := rounds * (synthFtso + synthFastUpdates + synthFdcInflation + synthFdcFee); total != offered {
				t.Errorf("claims add up to %d, offered %d", total, offered)
			}
		})
	}
}

// roundWithFinalizer returns a round in which only v is selected to finalize FTSO in the grace period.
func (e *syntheticEpoch) roundWithFinalizer(v synthVoter) ty.RoundId {
	var signers []common.Address
	var weights []uint16
	for _, voter := range e.voters {
		signers = append(signers, voter.signing)
		weights = append(weights, synthWeight)
	}
	set, err := voters.NewSet(signers, weights, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	for round := e.start; round <= e.end; round++ {
		selected, err := set.SelectVoters(new(big.Int).SetBytes(synthSeed), ftso.ProtocolId, uint32(round), params.Net.Ftso.FinalizationVoterSelectionThresholdWeightBips)
		if err != nil {
			e.t.Fatal(err)
		}
		if len(selected) == 1 && selected[v.signing] {
			return round
		}
	}
	e.t.Fatal("voter is never selected to finalize")
	return 0
}

func (e *syntheticEpoch) compare(got, want claimAmounts) {
	e.t.Helper()
	names := map[common.Address]string{params.Net.Ftso.BurnAddress: "burn", synthFinalizer: "finalizer"}
	for i, v := range e.voters {
		name := "voter " + string(rune('1'+i))
		names[v.identity], names[v.delegation] = name, name
		for _, node := range v.nodeIds {
			names[node] = name
		}
	}
	types := []string{"direct", "fee", "delegation", "staking", "cchain"}

	keys := maps.Clone(want)
	maps.Copy(keys, got)
	var differences []string
	for key := range keys {
		if got[key] != want[key] {
			differences = append(differences, fmt.Sprintf("%s %s (%s): got %d, want %d, difference %d",
				names[key.beneficiary], types[key.claimType], key.beneficiary, got[key], want[key], got[key]-want[key]))
		}
	}
	slices.Sort(differences)
	for _, difference := range differences {
		e.t.Error(difference)
	}
}
