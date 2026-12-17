package fsp

import (
	"encoding/binary"
	"encoding/hex"
	"fsp-rewards-calculator/common"
	"fsp-rewards-calculator/common/params"
	"fsp-rewards-calculator/common/ty"
	"fsp-rewards-calculator/logger"

	common2 "github.com/ethereum/go-ethereum/common"
	"github.com/flare-foundation/go-flare-common/pkg/database"
	"github.com/flare-foundation/go-flare-common/pkg/payload"
	"github.com/pkg/errors"
	"gorm.io/gorm"
)

// protocol ID (1) + voting round ID (4) + payload length (2).
const messageHeaderBytes = 7

func GetSubmit1(db *gorm.DB, fromRound ty.RoundId, toRound ty.RoundId) (map[uint8][]payload.Message, error) {
	logger.Info("Fetching submit1 for rounds %d-%d", fromRound, toRound)

	fromSec := params.Net.Epoch.VotingRoundStartSec(fromRound)
	toSec := params.Net.Epoch.VotingRoundRewardEndSec(toRound)

	msgs, err := querySubmissions(db, fromSec, toSec, common.FunctionSignatures.Submit1, params.Net.Contracts.Submission)
	if err != nil {
		return nil, errors.Errorf("error querying messages: %s", err)
	}

	logger.Info("Done fetching submit1 for rounds %d-%d", fromRound, toRound)
	return msgs, nil
}

func GetSubmit2(db *gorm.DB, fromRound ty.RoundId, toRound ty.RoundId) (map[uint8][]payload.Message, error) {
	logger.Info("Fetching submit2 for rounds %d-%d", fromRound, toRound)

	fromSec := params.Net.Epoch.VotingRoundStartSec(fromRound.Add(1))
	toSec := params.Net.Epoch.VotingRoundRewardEndSec(toRound + 1)

	msgs, err := querySubmissions(db, fromSec, toSec, common.FunctionSignatures.Submit2, params.Net.Contracts.Submission)
	if err != nil {
		return nil, errors.Errorf("error querying messages: %s", err)
	}

	logger.Info("Done fetching submit2 for rounds %d-%d", fromRound, toRound)
	return msgs, nil
}

func GetSubmitSignatures(db *gorm.DB, fromRound ty.RoundId, toRound ty.RoundId) (map[uint8][]payload.Message, error) {
	logger.Info("Fetching submitSignatures for rounds %d-%d", fromRound, toRound)

	fromSec := params.Net.Epoch.RevealDeadlineSec(ty.VotingEpochId(fromRound)+1) + 1
	toSec := params.Net.Epoch.VotingRoundRewardEndSec(toRound.Add(+params.Net.Ftso.AdditionalRewardFinalizationWindows))

	msgs, err := querySubmissions(db, fromSec, toSec, common.FunctionSignatures.SubmitSignatures, params.Net.Contracts.Submission)
	if err != nil {
		return nil, errors.Errorf("error querying messages: %s", err)
	}

	logger.Info("Done fetching submitSignatures for rounds %d-%d", fromRound, toRound)
	return msgs, nil
}

func GetFinalizations(db *gorm.DB, re *RewardEpoch, fromRound ty.RoundId, toRound ty.RoundId) (map[uint8][]*Finalization, error) {
	logger.Info("Fetching finalizations for rounds %d-%d", fromRound, toRound)

	fromSec := params.Net.Epoch.RevealDeadlineSec(ty.VotingEpochId(fromRound)+1) + 1
	toSec := params.Net.Epoch.VotingRoundRewardEndSec(toRound.Add(params.Net.Ftso.AdditionalRewardFinalizationWindows))

	txns, err := fetchTransactionsForContracts(
		db,
		[]common2.Address{params.Net.Contracts.Relay, params.Net.Contracts.OldRelay, params.Net.Contracts.RelayV2},
		common.FunctionSignatures.Relay,
		int64(fromSec),
		int64(toSec),
	)
	if err != nil {
		return nil, errors.Errorf("error fetching txns From DB: %s", err)
	}

	// Every round of an epoch is signed for, and finalized on, the epoch's Relay. A call to the other one
	// verifies under a different digest, and the target, not the receipt, decides: a call to an address
	// without code succeeds without running any Relay.
	relayV2 := params.RelayV2Active(re.Epoch)
	finalizationsByProtocol := map[uint8][]*Finalization{}
	for _, txn := range txns {
		if relayV2 != (common2.HexToAddress(txn.ToAddress) == params.Net.Contracts.RelayV2) {
			continue
		}
		finalization, err := DecodeFinalization(txn.Input[8:], relayV2)
		if err != nil {
			logger.Debug("error parsing finalization, skipping: %+v", err)
			continue
		}
		if finalization == nil { // a new signing policy, not a protocol message
			continue
		}

		if !finalization.Policy.Equals(re.Policy) {
			logger.Debug("Finalization signing policy does not match expected, skipping")
			continue
		}

		txnEpoch := params.Net.Epoch.VotingEpochForTimeSec(txn.Timestamp)
		expectedRound := ty.RoundId(txnEpoch - 1)
		round := finalization.MerkleRoot.Round
		if round != expectedRound {
			logger.Debug("finalization round %d does not match expected round %d, skipping", round, expectedRound)
			continue
		}
		if round < fromRound || round > toRound {
			logger.Debug("finalization round %d is not in range [%d, %d], skipping", round, fromRound, toRound)
			continue
		}

		finalization.Info = TxInfo{
			From:         common2.HexToAddress(txn.FromAddress),
			TimestampSec: txn.Timestamp,
			Reverted:     txn.Status != 1,
		}

		protocolId := uint8(finalization.MerkleRoot.ProtocolId)
		if _, ok := finalizationsByProtocol[protocolId]; !ok {
			finalizationsByProtocol[protocolId] = []*Finalization{}
		}
		finalizationsByProtocol[protocolId] = append(finalizationsByProtocol[protocolId], finalization)
	}

	logger.Info("Done fetching finalizations for rounds %d-%d", fromRound, toRound)
	return finalizationsByProtocol, nil
}

func querySubmissions(db *gorm.DB, fromSec uint64, toSec uint64, signature [4]byte, contractAddress common2.Address) (map[uint8][]payload.Message, error) {
	txns, err := fetchTransactions(db, contractAddress, signature, int64(fromSec), int64(toSec))
	if err != nil {
		return nil, errors.Errorf("error fetching txns From DB: %s", err)
	}

	messagesByProtocol := map[uint8][]payload.Message{}
	for _, tx := range txns {
		messages, err := extractMessages(&tx)
		if err != nil {
			logger.Debug("error extracting payloads, skipping submission: %s", err)
			continue
		}

		for _, message := range messages {
			messagesByProtocol[message.ProtocolID] = append(messagesByProtocol[message.ProtocolID], message)
		}
	}

	return messagesByProtocol, nil
}

// extractMessages decodes the messages in the calldata of a Submission call, in calldata order. The TS
// implementation keeps every message when a protocol appears more than once, while
// payload.ExtractPayloads rejects such a transaction.
func extractMessages(tx *database.Transaction) ([]payload.Message, error) {
	data, err := hex.DecodeString(tx.Input)
	if err != nil {
		return nil, errors.Wrap(err, "input is not a valid hex string")
	}
	if len(data) < 4 {
		return nil, errors.New("no function selector")
	}
	data = data[4:]

	var messages []payload.Message
	for len(data) > 0 {
		if len(data) < messageHeaderBytes {
			return nil, errors.New("message header truncated")
		}
		end := messageHeaderBytes + int(binary.BigEndian.Uint16(data[5:7]))
		if len(data) < end {
			return nil, errors.New("message payload truncated")
		}
		messages = append(messages, payload.Message{
			From:             common2.HexToAddress(tx.FromAddress),
			Selector:         tx.FunctionSig,
			ProtocolID:       data[0],
			VotingRound:      binary.BigEndian.Uint32(data[1:5]),
			Timestamp:        tx.Timestamp,
			BlockNumber:      tx.BlockNumber,
			TransactionIndex: tx.TransactionIndex,
			Payload:          data[messageHeaderBytes:end],
		})
		data = data[end:]
	}
	return messages, nil
}

// fetchTransactions retrieves transactions from the database that match the given criteria.
// This is an optimised version that selects only the necessary columns.
func fetchTransactions(
	db *gorm.DB, toAddress common2.Address, functionSel [4]byte, from int64, to int64,
) ([]database.Transaction, error) {
	return fetchTransactionsForContracts(db, []common2.Address{toAddress}, functionSel, from, to)
}

func fetchTransactionsForContracts(
	db *gorm.DB, toAddresses []common2.Address, functionSel [4]byte, from int64, to int64,
) ([]database.Transaction, error) {
	var transactions []database.Transaction
	addresses := make([]string, 0, len(toAddresses))
	for _, toAddress := range toAddresses {
		addresses = append(addresses, hex.EncodeToString(toAddress[:]))
	}

	err := db.Model(database.Transaction{}).
		Where(
			"to_address IN ? AND function_sig = ? AND timestamp >= ? AND timestamp <= ?",
			addresses,
			hex.EncodeToString(functionSel[:]),
			from, to,
		).
		Order("timestamp ASC").
		Order("block_number ASC").
		Order("transaction_index ASC").
		// Optimisation: select only the necessary columns
		Select("function_sig", "input", "block_number", "transaction_index", "from_address", "to_address", "status", "timestamp").
		Find(&transactions).Error
	if err != nil {
		return nil, err
	}

	return transactions, nil
}
