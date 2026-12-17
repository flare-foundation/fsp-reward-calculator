package rewards

import (
	"crypto/ecdsa"
	"encoding/binary"
	"encoding/hex"
	common2 "fsp-rewards-calculator/common"
	"fsp-rewards-calculator/common/fdc"
	"fsp-rewards-calculator/common/fsp"
	"fsp-rewards-calculator/common/ftso"
	"fsp-rewards-calculator/common/params"
	"fsp-rewards-calculator/common/ty"
	"fsp-rewards-calculator/contracts/calculator"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/flare-foundation/go-flare-common/pkg/contracts"
	"github.com/flare-foundation/go-flare-common/pkg/contracts/fdchub"
	"github.com/flare-foundation/go-flare-common/pkg/contracts/fumanager"
	"github.com/flare-foundation/go-flare-common/pkg/contracts/fupdater"
	"github.com/flare-foundation/go-flare-common/pkg/contracts/offers"
	"github.com/flare-foundation/go-flare-common/pkg/contracts/registry"
	"github.com/flare-foundation/go-flare-common/pkg/contracts/relay"
	"github.com/flare-foundation/go-flare-common/pkg/contracts/system"
	"github.com/flare-foundation/go-flare-common/pkg/database"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// The synthetic epoch is a Coston reward epoch in which six equally weighted voters do everything
// right. The amounts are chosen so that every share is a whole number, also when split between five voters.
const (
	synthEpoch      = ty.RewardEpochId(5900)
	synthVoters     = 6
	synthWeight     = 1000 // signing policy weight
	synthDelegation = 100  // capped WNat weight
	synthStake      = 300  // node weight, only the last voter has a node
	synthFeeBips    = 2000

	// Rewards per voting round.
	synthFtso         = 30000
	synthFastUpdates  = 3000
	synthFdcInflation = 27000
	synthFdcFee       = 3000

	// Seconds after the start of the voting epoch.
	commitOffset       = 10
	revealOffset       = 10
	signatureOffset    = 50 // in the grace period for signatures, which ends at 59
	graceFinalOffset   = 60 // in the grace period for finalizations, which ends at 65
	finalizationOffset = 70
)

var (
	synthFeeds     = []fsp.FeedId{{1, 'A'}, {1, 'B'}}
	synthMedians   = []int32{10002, 5000002}
	synthSeed      = crypto.Keccak256([]byte("synthetic seed"))
	synthFinalizer = common.HexToAddress("0xf1")
	synthFdcType   = common.HexToHash("0xa1")
	synthFdcSource = common.HexToHash("0xa2")
)

type synthVoter struct {
	key                                *ecdsa.PrivateKey
	identity, submit, submitSignatures common.Address
	signing, delegation                common.Address
	nodeIds                            [][20]byte
	nodeWeights                        []*big.Int
}

type synthTxKey struct {
	selector [4]byte
	round    ty.RoundId
	sender   int // voter index, or the protocol for relay calls
}

// syntheticEpoch holds the indexer rows of the epoch. Tests change them before calling calculate.
type syntheticEpoch struct {
	t          *testing.T
	start, end ty.RoundId
	voters     []synthVoter
	policy     []byte
	txs        map[synthTxKey]*database.Transaction
	extra      []*database.Transaction
	logs       []database.Log
}

func newSyntheticEpoch(t *testing.T) *syntheticEpoch {
	params.InitNetwork("coston")
	e := &syntheticEpoch{
		t:     t,
		start: params.Net.Epoch.ExpectedFirstVotingRoundForRewardEpoch(synthEpoch),
		end:   params.Net.Epoch.ExpectedFirstVotingRoundForRewardEpoch(synthEpoch+1) - 1,
		txs:   map[synthTxKey]*database.Transaction{},
	}
	for i := range synthVoters {
		e.voters = append(e.voters, newSynthVoter(i))
	}
	last := &e.voters[synthVoters-1]
	last.nodeIds = [][20]byte{{0xee}}
	last.nodeWeights = []*big.Int{big.NewInt(synthStake)}

	for epoch := synthEpoch - 1; epoch <= synthEpoch+1; epoch++ {
		e.addRewardEpochEvents(epoch)
	}
	before := ty.RoundId(params.Net.Ftso.RandomGenerationBenchingWindow)
	after := ty.RoundId(params.Net.Ftso.FutureSecureRandomWindow)
	for round := e.start - before; round <= e.end+after; round++ {
		e.addSubmissions(round)
	}
	for round := e.start; round <= e.end; round++ {
		e.addRoundEvents(round)
		e.addSignatures(round)
	}
	return e
}

func newSynthVoter(i int) synthVoter {
	key, err := crypto.ToECDSA(crypto.Keccak256([]byte("synthetic voter"), []byte{byte(i)}))
	if err != nil {
		panic(err)
	}
	address := func(role byte) common.Address { return common.Address{role, 19: byte(i + 1)} }
	return synthVoter{
		key:              key,
		identity:         address(1),
		submit:           address(2),
		submitSignatures: address(3),
		delegation:       address(4),
		signing:          crypto.PubkeyToAddress(key.PublicKey),
	}
}

func (e *syntheticEpoch) addRewardEpochEvents(epoch ty.RewardEpochId) {
	rounds := int64(params.Net.Epoch.RewardEpochDurationInVotingEpochs)
	net := params.Net.Contracts
	id := big.NewInt(int64(epoch))
	startRound := params.Net.Epoch.ExpectedFirstVotingRoundForRewardEpoch(epoch)
	start := params.Net.Epoch.VotingRoundStartSec(startRound)

	var feedIds, decimals, bands []byte
	var fuFeeds []fumanager.IFastUpdatesConfigurationFeedConfiguration
	for _, id := range synthFeeds {
		feedIds = append(feedIds, id[:]...)
		decimals = append(decimals, 2)
		bands = append(bands, 0, 0x27, 0x10) // 1%, wide enough for every voter
		// Fast updates list the feeds in the opposite order, so mixing up the two indexes burns the reward.
		fuFeeds = append([]fumanager.IFastUpdatesConfigurationFeedConfiguration{
			{FeedId: id, RewardBandValue: 1000, InflationShare: big.NewInt(1)},
		}, fuFeeds...)
	}
	// A primary band share of zero splits the median reward equally. The primary band would include
	// voters on its boundary at random.
	e.addLog(contracts.MustABI(offers.OffersMetaData), "InflationRewardsOffered", net.FtsoRewardOffersManager, start-7000,
		id, feedIds, decimals, big.NewInt(synthFtso*rounds), uint16(5000), big.NewInt(0), bands, uint16(0))
	e.addLog(contracts.MustABI(fumanager.FUManagerMetaData), "InflationRewardsOffered", net.FastUpdateIncentiveManager, start-7000,
		id, fuFeeds, big.NewInt(synthFastUpdates*rounds))
	e.addLog(contracts.MustABI(fdchub.FdcHubMetaData), "InflationRewardsOffered", net.FdcHub, start-7000,
		id, []fdchub.IFdcInflationConfigurationsFdcConfiguration{{
			AttestationType: synthFdcType, Source: synthFdcSource,
			InflationShare: big.NewInt(1), MinRequestsThreshold: 1, Mode: new(big.Int),
		}}, big.NewInt(synthFdcInflation*rounds))

	var signers []common.Address
	var weights []uint16
	for _, v := range e.voters {
		signers = append(signers, v.signing)
		weights = append(weights, synthWeight)
		e.addLog(contracts.MustABI(calculator.CalculatorMetaData), "VoterRegistrationInfo", net.FlareSystemsCalculator, start-3600,
			v.identity, uint32(epoch), v.delegation, uint16(synthFeeBips), big.NewInt(synthDelegation), big.NewInt(synthDelegation), v.nodeIds, v.nodeWeights)
		e.addLog(contracts.MustABI(registry.RegistryMetaData), "VoterRegistered", net.VoterRegistry, start-3600,
			v.identity, uint32(epoch), v.signing, v.submit, v.submitSignatures, registry.PublicKey{}, big.NewInt(synthWeight), registry.Signature{})
	}

	const threshold = synthVoters * synthWeight / 2
	policy := binary.BigEndian.AppendUint16(nil, synthVoters)
	policy = append(policy, byte(epoch>>16), byte(epoch>>8), byte(epoch))
	policy = binary.BigEndian.AppendUint32(policy, uint32(startRound))
	policy = binary.BigEndian.AppendUint16(policy, threshold)
	policy = append(policy, synthSeed...)
	for i := range signers {
		policy = append(policy, signers[i][:]...)
		policy = binary.BigEndian.AppendUint16(policy, weights[i])
	}
	if epoch == synthEpoch {
		e.policy = policy
	}
	e.addLog(contracts.MustABI(relay.RelayMetaData), "SigningPolicyInitialized", net.Relay, start-1800,
		id, uint32(startRound), uint16(threshold), new(big.Int).SetBytes(synthSeed), signers, weights, policy, start-1800)
	e.addLog(contracts.MustABI(system.FlareSystemsManagerMetaData), "RewardEpochStarted", net.FlareSystemsManager, start,
		id, uint32(startRound), start)
}

// addSubmissions adds the commits of a round, and the reveals and bitvotes that follow.
func (e *syntheticEpoch) addSubmissions(round ty.RoundId) {
	for i, v := range e.voters {
		e.setTx(common2.FunctionSignatures.Submit1, round, i, v.submit, secondOf(round, commitOffset+i),
			message(ftso.ProtocolId, round, commitment(v, i, round)))
		e.setTx(common2.FunctionSignatures.Submit2, round, i, v.submit, secondOf(round+1, revealOffset+i),
			message(ftso.ProtocolId, round, reveal(i, round)), message(fdc.ProtocolId, round, bitVote))
	}
}

// addRoundEvents adds the attestation request and the fast updates of a round.
func (e *syntheticEpoch) addRoundEvents(round ty.RoundId) {
	net := params.Net.Contracts
	e.addLog(contracts.MustABI(fdchub.FdcHubMetaData), "AttestationRequest", net.FdcHub, secondOf(round, 5),
		append(synthFdcType[:], synthFdcSource[:]...), big.NewInt(synthFdcFee))

	updater := contracts.MustABI(fupdater.FUpdaterMetaData)
	for i, v := range e.voters {
		e.addLog(updater, "FastUpdateFeedsSubmitted", net.FastUpdater, secondOf(round, 20+i), uint32(round), v.signing)
	}
	values := []*big.Int{big.NewInt(int64(synthMedians[1])), big.NewInt(int64(synthMedians[0]))}
	e.addLog(updater, "FastUpdateFeeds", net.FastUpdater, secondOf(round+1, 1), big.NewInt(int64(round)), values, []int8{2, 2})
}

// addSignatures adds the signatures and finalizations of a round for both protocols.
func (e *syntheticEpoch) addSignatures(round ty.RoundId) {
	for i, v := range e.voters {
		e.setTx(common2.FunctionSignatures.SubmitSignatures, round, i, v.submitSignatures, secondOf(round+1, signatureOffset),
			message(ftso.ProtocolId, round, signaturePayload(v, merkleRoot(ftso.ProtocolId, round), nil)),
			message(fdc.ProtocolId, round, signaturePayload(v, merkleRoot(fdc.ProtocolId, round), bitVote)))
	}
	for _, protocol := range []byte{ftso.ProtocolId, fdc.ProtocolId} {
		root := merkleRoot(protocol, round)
		call := append(slices.Clone(e.policy), root...)
		call = binary.BigEndian.AppendUint16(call, synthVoters)
		for i, v := range e.voters {
			call = append(call, sign(v, root)...)
			call = binary.BigEndian.AppendUint16(call, uint16(i))
		}
		tx := e.setTx(common2.FunctionSignatures.Relay, round, int(protocol), synthFinalizer, secondOf(round+1, finalizationOffset), call)
		tx.ToAddress = hex.EncodeToString(params.Net.Contracts.Relay[:])
	}
}

func (e *syntheticEpoch) setTx(selector [4]byte, round ty.RoundId, sender int, from common.Address, timestamp uint64, calldata ...[]byte) *database.Transaction {
	tx := newTx(selector, from, timestamp, calldata...)
	e.txs[synthTxKey{selector, round, sender}] = tx
	return tx
}

func (e *syntheticEpoch) addTx(selector [4]byte, from common.Address, timestamp uint64, calldata ...[]byte) {
	e.extra = append(e.extra, newTx(selector, from, timestamp, calldata...))
}

func newTx(selector [4]byte, from common.Address, timestamp uint64, calldata ...[]byte) *database.Transaction {
	return &database.Transaction{
		FunctionSig: hex.EncodeToString(selector[:]),
		Input:       hex.EncodeToString(slices.Concat(append([][]byte{selector[:]}, calldata...)...)),
		BlockNumber: timestamp,
		FromAddress: hex.EncodeToString(from[:]),
		ToAddress:   hex.EncodeToString(params.Net.Contracts.Submission[:]),
		Status:      1,
		Timestamp:   timestamp,
	}
}

func (e *syntheticEpoch) addLog(contract *abi.ABI, name string, address common.Address, timestamp uint64, args ...any) {
	event := contracts.MustEvent(contract, name)
	topics := [4]string{hex.EncodeToString(event.ID[:]), database.NullTopic, database.NullTopic, database.NullTopic}
	var data []any
	indexed := 0
	for i, input := range event.Inputs {
		if !input.Indexed {
			data = append(data, args[i])
			continue
		}
		topic, err := abi.MakeTopics([]any{args[i]})
		if err != nil {
			e.t.Fatalf("%s topic %s: %v", name, input.Name, err)
		}
		indexed++
		topics[indexed] = hex.EncodeToString(topic[0][0][:])
	}
	packed, err := event.Inputs.NonIndexed().Pack(data...)
	if err != nil {
		e.t.Fatalf("%s: %v", name, err)
	}
	e.logs = append(e.logs, database.Log{
		Address: hex.EncodeToString(address[:]),
		Data:    hex.EncodeToString(packed),
		Topic0:  topics[0], Topic1: topics[1], Topic2: topics[2], Topic3: topics[3],
		LogIndex:    uint64(len(e.logs)),
		Timestamp:   timestamp,
		BlockNumber: timestamp,
	})
}

// calculate writes the rows to an in-memory database and returns the resulting claims.
func (e *syntheticEpoch) calculate() claimAmounts {
	e.t.Helper()
	e.t.Chdir(e.t.TempDir()) // the calculator writes result files to the working directory

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		e.t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		e.t.Fatal(err)
	}
	defer sqlDB.Close()      //nolint:errcheck
	sqlDB.SetMaxOpenConns(1) // every connection to :memory: is a separate database

	txs := slices.Clone(e.extra)
	for _, tx := range e.txs {
		txs = append(txs, tx)
	}
	for i, tx := range txs {
		tx.TransactionIndex = uint64(i)
	}
	states := []database.State{
		{Name: "first_database_block", BlockTimestamp: params.Net.Epoch.ExpectedRewardEpochStartTimeSec(synthEpoch - 2)},
		{Name: "last_database_block", BlockTimestamp: params.Net.Epoch.ExpectedRewardEpochStartTimeSec(synthEpoch + 2)},
	}

	// The columns are untyped because SQLite gives the models' "string" type numeric affinity, which
	// turns all-digit hex into a number.
	for _, step := range []*gorm.DB{
		db.Exec("CREATE TABLE states (id INTEGER PRIMARY KEY, name, `index`, block_timestamp, updated DATETIME)"),
		db.Exec(`CREATE TABLE transactions (id INTEGER PRIMARY KEY, hash, function_sig, input, block_number, block_hash,
			transaction_index, from_address, to_address, status, value, gas_price, gas, timestamp, signature)`),
		db.Exec(`CREATE TABLE logs (id INTEGER PRIMARY KEY, transaction_id, address, data, topic0, topic1, topic2, topic3,
			transaction_hash, log_index, timestamp, block_number)`),
		db.Create(&states),
		db.CreateInBatches(txs, 500),
		db.CreateInBatches(e.logs, 500),
	} {
		if step.Error != nil {
			e.t.Fatal(step.Error)
		}
	}

	claims := claimAmounts{}
	for _, c := range CalculateResults(db, synthEpoch).RewardClaims {
		claims[claimKey{c.Claim.Beneficiary, c.Claim.Type}] += c.Claim.Amount.Int64()
	}
	return claims
}

func secondOf(round ty.RoundId, offset int) uint64 {
	return params.Net.Epoch.VotingRoundStartSec(round) + uint64(offset)
}

func message(protocol byte, round ty.RoundId, payload []byte) []byte {
	return append(messageHeader(protocol, round, len(payload)), payload...)
}

func messageHeader(protocol byte, round ty.RoundId, length int) []byte {
	header := binary.BigEndian.AppendUint32([]byte{protocol}, uint32(round))
	return binary.BigEndian.AppendUint16(header, uint16(length))
}

// bitVote confirms the only attestation request of the round: the number of requests, then the bits.
var bitVote = []byte{0, 1, 1}

func reveal(voter int, round ty.RoundId) []byte {
	payload := crypto.Keccak256([]byte{byte(voter)}, big.NewInt(int64(round)).Bytes())
	for _, median := range synthMedians {
		// The voters' values are consecutive around the median, encoded in excess-2^31.
		payload = binary.BigEndian.AppendUint32(payload, uint32(median-2+int32(voter))+1<<31)
	}
	return payload
}

func commitment(v synthVoter, voter int, round ty.RoundId) []byte {
	revealed := reveal(voter, round)
	hash := common2.CommitHash(v.submit, uint32(round), common.BytesToHash(revealed[:32]), revealed[32:])
	return hash[:]
}

// merkleRoot returns the message voters sign: protocol, round, secure random flag and an arbitrary root.
func merkleRoot(protocol byte, round ty.RoundId) []byte {
	root := binary.BigEndian.AppendUint32([]byte{protocol}, uint32(round))
	root = append(root, 1)
	return append(root, crypto.Keccak256(root)...)
}

func sign(v synthVoter, message []byte) []byte {
	signature, err := crypto.Sign(accounts.TextHash(crypto.Keccak256(message)), v.key)
	if err != nil {
		panic(err)
	}
	return append([]byte{signature[64] + 27}, signature[:64]...)
}

func signaturePayload(v synthVoter, root []byte, unsigned []byte) []byte {
	return slices.Concat([]byte{1}, sign(v, root), unsigned)
}
