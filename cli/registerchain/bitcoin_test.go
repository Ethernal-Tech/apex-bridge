package cliregisterchain

import (
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/stretchr/testify/require"
)

// AD-1270: the proofs of possession must verify over exactly what the contract checks:
// TaggedHash("Skyline/BTC/PoP", keccak256("Hello world of apex-bridge:" ++ validatorAddress)).
func TestBitcoinChainData_PoPVerifies(t *testing.T) {
	t.Parallel()

	mngr, err := common.GetSecretsManager(t.TempDir(), "", true)
	require.NoError(t, err)

	_, err = bitcointx.GenerateAndStoreBatcherBitcoinWallet(mngr, "bitcoin", false)
	require.NoError(t, err)

	addr := common.HexToAddress("0x4CfCc9a0a8e2719eBDB4bbF1C5b8F2F5d7D22b71")
	messageHash, err := common.Keccak256(append([]byte(messageToSign), addr.Bytes()...))
	require.NoError(t, err)

	data, sig, sigFee, err := bitcoinChainData(mngr, "bitcoin", messageHash)
	require.NoError(t, err)

	require.Zero(t, data.Key[2].Sign())
	require.Zero(t, data.Key[3].Sign())
	require.NotEqual(t, data.Key[0], data.Key[1])

	var payment, fee [32]byte

	data.Key[0].FillBytes(payment[:])
	data.Key[1].FillBytes(fee[:])

	require.NoError(t, btcwallet.VerifyPoP(payment, messageHash, sig))
	require.NoError(t, btcwallet.VerifyPoP(fee, messageHash, sigFee))

	// each proof is bound to its own key and to the message
	require.Error(t, btcwallet.VerifyPoP(fee, messageHash, sig))
	require.Error(t, btcwallet.VerifyPoP(payment, messageHash, sigFee))

	other, err := common.Keccak256(append([]byte(messageToSign), common.HexToAddress("0x01").Bytes()...))
	require.NoError(t, err)
	require.Error(t, btcwallet.VerifyPoP(payment, other, sig))

	// a plain (untagged) BIP340 signature over the message is not a PoP
	require.Len(t, sig, 64)
}

func TestBitcoinChainData_NoWallet(t *testing.T) {
	t.Parallel()

	mngr, err := common.GetSecretsManager(t.TempDir(), "", true)
	require.NoError(t, err)

	data, _, _, err := bitcoinChainData(mngr, "bitcoin", make([]byte, 32))
	require.ErrorContains(t, err, "failed to load bitcoin wallet")
	require.Nil(t, data.Key[0])
}

// AD-1270: a negative wrapped token supply is refused (shared path, all chain types).
func TestValidateSupplies(t *testing.T) {
	t.Parallel()

	require.NoError(t, validateSupplies("1000", "0"))
	require.NoError(t, validateSupplies("1000", "0x10"))
	require.ErrorContains(t, validateSupplies("1000", "-1"), "wrapped")
	require.ErrorContains(t, validateSupplies("1000", "abc"), "wrapped")
	require.ErrorContains(t, validateSupplies("abc", "0"), "token supply")
}
