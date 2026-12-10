package common

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unsafe"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	infracommon "github.com/Ethernal-Tech/cardano-infrastructure/common"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer/gouroboros"
	cardanowallet "github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	solanawallet "github.com/Ethernal-Tech/solana-infrastructure/wallet"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/gagliardetto/solana-go"
	"github.com/sethvargo/go-retry"
	"golang.org/x/crypto/sha3"
	"golang.org/x/exp/constraints"
)

const (
	waitForAmountRetryCount = 144 // 144 * 5 = 12 min
	waitForAmountWaitTime   = time.Second * 5
)

func IsValidHTTPURL(input string) bool {
	u, err := url.Parse(input)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}

	return IsValidNetworkAddress(u.Host)
}

func IsValidNetworkAddress(input string) bool {
	host, port, err := net.SplitHostPort(input)
	if err != nil {
		// If there's an error, it might be because the port is not included, so treat the input as the host
		if !strings.Contains(err.Error(), "missing port in address") {
			return false
		}

		host = input
	} else if portVal, err := strconv.ParseInt(port, 10, 32); err != nil || portVal < 0 {
		return false
	}

	// Check if host is a valid IP address
	if net.ParseIP(host) != nil {
		return true
	}

	// Check if the host is a valid domain name by trying to resolve it
	_, err = net.LookupHost(host)

	return err == nil
}

func HexToAddress(s string) ethcommon.Address {
	return ethcommon.HexToAddress(s)
}

func DecodeHex(s string) ([]byte, error) {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		s = s[2:]
	}

	return hex.DecodeString(s)
}

func GetRequiredSignaturesForConsensus(cnt uint64) uint64 {
	return cnt*2/3 + 1
}

// the context is cancelled or expired.
func RetryForever(ctx context.Context, interval time.Duration, fn func(context.Context) error) error {
	err := retry.Do(ctx, retry.NewConstant(interval), func(context.Context) error {
		// Execute function and end retries if no error or context done
		err := fn(ctx)
		if IsContextDoneErr(err) || errors.Is(err, indexer.ErrBlockIndexerFatal) {
			return err
		}

		if err == nil {
			return nil
		}

		// Retry on all other errors
		return retry.RetryableError(err)
	})

	return err
}

// IsContextDoneErr returns true if the error is due to the context being cancelled
// or expired. This is useful for determining if a function should retry.
func IsContextDoneErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// SplitString splits large string into slice of substrings
func SplitString(s string, mxlen int) (res []string) {
	for i := 0; i < len(s); i += mxlen {
		res = append(res, s[i:min(i+mxlen, len(s))])
	}

	return res
}

// MulPercentage multuple value with percentage and divide with 100
func MulPercentage(value *big.Int, percentage uint64) *big.Int {
	res := new(big.Int).Mul(value, new(big.Int).SetUint64(percentage))

	return res.Div(res, big.NewInt(100))
}

// Keccak256 calculates the Keccak256
func Keccak256(v ...[]byte) ([]byte, error) {
	h := sha3.NewLegacyKeccak256()

	for _, i := range v {
		_, err := h.Write(i)
		if err != nil {
			return nil, err
		}
	}

	return h.Sum(nil), nil
}

// BitcoinTxHashBytesToString returns the txid of a Bitcoin transaction in the display order used by
// Bitcoin Core, block explorers and RPC: the byte-reversed form of the double SHA-256 that is kept
// in the wire (internal) order. TxHashBytesToString cannot be used for it, because a txid has the
// same length as a Cardano hash and the two cannot be told apart by length. It returns an empty
// string for input that is not 32 bytes.
func BitcoinTxHashBytesToString(hash []byte) string {
	h, err := chainhash.NewHash(hash)
	if err != nil {
		return ""
	}

	return h.String()
}

func TxHashBytesToString(hash []byte) string {
	if len(hash) > HashSize {
		sig := solana.SignatureFromBytes(hash)

		return sig.String()
	}

	return NewHashFromBytes(hash).String()
}

const (
	DfmDecimals     = 6
	WeiDecimals     = 18
	LamportDecimals = 9
)

func DfmToWei(dfm *big.Int) *big.Int {
	wei := new(big.Int).Set(dfm)
	base := big.NewInt(10)

	return wei.Mul(wei, base.Exp(base, big.NewInt(WeiDecimals-DfmDecimals), nil))
}

func WeiToDfm(wei *big.Int) *big.Int {
	dfm := new(big.Int).Set(wei)
	base := big.NewInt(10)
	dfm.Div(dfm, base.Exp(base, big.NewInt(WeiDecimals-DfmDecimals), nil))

	return dfm
}

func DfmToLamports(dfm *big.Int) *big.Int {
	lamports := new(big.Int).Set(dfm)
	base := big.NewInt(10)

	return lamports.Mul(lamports, base.Exp(base, big.NewInt(LamportDecimals-DfmDecimals), nil))
}

func LamportsToDfm(lamports *big.Int) *big.Int {
	dfm := new(big.Int).Set(lamports)
	base := big.NewInt(10)

	return dfm.Div(dfm, base.Exp(base, big.NewInt(LamportDecimals-DfmDecimals), nil))
}

func LamportsToWei(lamports *big.Int) *big.Int {
	wei := new(big.Int).Set(lamports)
	base := big.NewInt(10)

	return wei.Mul(wei, base.Exp(base, big.NewInt(WeiDecimals-LamportDecimals), nil))
}

func WeiToLamport(wei *big.Int) *big.Int {
	lamport := new(big.Int).Set(wei)
	base := big.NewInt(10)
	lamport.Div(lamport, base.Exp(base, big.NewInt(WeiDecimals-LamportDecimals), nil))

	return lamport
}

func WeiToDfmCeil(wei *big.Int) *big.Int {
	dfm := new(big.Int).Set(wei)
	base := big.NewInt(10)
	mod := new(big.Int)
	dfm.DivMod(dfm, base.Exp(base, big.NewInt(WeiDecimals-DfmDecimals), nil), mod)

	if mod.BitLen() > 0 { // for zero big.Int BitLen() == 0
		dfm.Add(dfm, big.NewInt(1))
	}

	return dfm
}

func LamportToWei(lamport *big.Int) *big.Int {
	wei := new(big.Int).Set(lamport)
	base := big.NewInt(10)

	return wei.Mul(wei, base.Exp(base, big.NewInt(WeiDecimals-LamportDecimals), nil))
}

const (
	// SatsDecimals is the number of decimals of a satoshi amount (1 BTC = 10^8 sats).
	SatsDecimals = 8
	// MaxBitcoinSupplySats is the largest amount of satoshis that can exist (21 million BTC);
	// bigger amounts are refused by the converters.
	MaxBitcoinSupplySats = int64(21_000_000) * 100_000_000
	// SatsPerDfm is the number of satoshis in one Cardano DFM (8 - 6 decimals).
	SatsPerDfm = int64(100)
)

var (
	// ErrSatsOutOfRange is returned for a negative amount or one above MaxBitcoinSupplySats.
	ErrSatsOutOfRange = errors.New("bitcoin amount out of range")
	// ErrWeiNotWholeSats is returned by WeiToSats for an amount that is not a multiple of 10^10 wei.
	ErrWeiNotWholeSats = errors.New("wei amount is not a whole number of satoshis")
)

var (
	satsToWeiFactor = new(big.Int).Exp(big.NewInt(10), big.NewInt(WeiDecimals-SatsDecimals), nil)
	maxSatsBig      = big.NewInt(MaxBitcoinSupplySats)
)

// SatsToWei converts satoshis (8 decimals) to the 18-decimal amount used on the bridge chain
// (multiplication by 10^10). It returns ErrSatsOutOfRange for a negative amount or one above
// MaxBitcoinSupplySats. The argument is not modified.
func SatsToWei(sats *big.Int) (*big.Int, error) {
	if sats == nil || sats.Sign() < 0 || sats.Cmp(maxSatsBig) > 0 {
		return nil, ErrSatsOutOfRange
	}

	return new(big.Int).Mul(sats, satsToWeiFactor), nil
}

// WeiToSats converts an 18-decimal amount to satoshis (division by 10^10). An amount that is not a
// multiple of 10^10 wei is REJECTED with ErrWeiNotWholeSats instead of being floored, so that no
// value is silently dropped on the Bitcoin side; callers that want to round must do so
// explicitly. A negative amount or a result above MaxBitcoinSupplySats gives ErrSatsOutOfRange.
// The argument is not modified.
func WeiToSats(wei *big.Int) (*big.Int, error) {
	if wei == nil || wei.Sign() < 0 {
		return nil, ErrSatsOutOfRange
	}

	sats, rem := new(big.Int).QuoRem(wei, satsToWeiFactor, new(big.Int))
	if rem.Sign() != 0 {
		return nil, ErrWeiNotWholeSats
	}

	if sats.Cmp(maxSatsBig) > 0 {
		return nil, ErrSatsOutOfRange
	}

	return sats, nil
}

// SplitSatsForDfm splits a Bitcoin amount that is bridged to a 6-decimal (DFM) chain such as
// Cardano. Only multiples of SatsPerDfm (100 sats) can be represented there, so the amount is
// split into the bridgeable part and a remainder in [0, 99] that is not paid out; the caller adds
// the remainder to the bridging fee. bridged + remainder == sats always holds. A negative or
// nil amount gives ErrSatsOutOfRange.
func SplitSatsForDfm(sats *big.Int) (bridged, remainder *big.Int, err error) {
	if sats == nil || sats.Sign() < 0 || sats.Cmp(maxSatsBig) > 0 {
		return nil, nil, ErrSatsOutOfRange
	}

	remainder = new(big.Int).Mod(sats, big.NewInt(SatsPerDfm))
	bridged = new(big.Int).Sub(sats, remainder)

	return bridged, remainder, nil
}

func isBech32Address(addr string) bool {
	lower := strings.ToLower(addr)

	return strings.HasPrefix(lower, "bc1") || strings.HasPrefix(lower, "tb1") || strings.HasPrefix(lower, "bcrt1")
}

// IsValidBitcoinAddress reports whether addr can receive a payout on the given network: bech32
// P2WPKH/P2WSH, bech32m P2TR and base58 P2PKH/P2SH. An address of another network, an
// unsupported type (bare pubkey, future witness versions, pay-to-anchor) or a bad checksum is
// rejected.
func IsValidBitcoinAddress(addr string, network btccommon.Network) bool {
	params, err := network.Params()
	if err != nil {
		return false
	}

	decoded, err := address.DecodeAddress(addr, params)
	if err != nil || !decoded.IsForNet(params) {
		return false
	}

	// The decoder maps every 20-byte witness program to a v0 P2WPKH address whatever the version
	// and checksum variant of the string are (e.g. a bech32m "v1" address with a 20-byte program),
	// so the payout script would differ from the one the sender sees. Require that the decoded
	// address encodes back to exactly the input. Bech32 is case-insensitive (all lower or all
	// upper); base58 is compared exactly.
	if enc := decoded.EncodeAddress(); enc != addr && !(isBech32Address(addr) && strings.EqualFold(enc, addr)) {
		return false
	}

	switch decoded.(type) {
	case *address.AddressPubKeyHash, *address.AddressScriptHash,
		*address.AddressWitnessPubKeyHash, *address.AddressWitnessScriptHash, *address.AddressTaproot:
		return true
	default:
		return false
	}
}

type IsRecoverableErrorFn func(err error) bool

var ErrExecutionTimeout = errors.New("timeout while trying to execute with retry")

// ExecuteWithRetry attempts to execute the provided executeFn function multiple times
// if the call fails with a recoverable error. It retries up to numRetries times.
func ExecuteWithRetry(ctx context.Context,
	numRetries int, waitTime time.Duration,
	executeFn func(ctx context.Context) (bool, error),
	isRecoverableError ...IsRecoverableErrorFn,
) error {
	for count := 0; count < numRetries; count++ {
		stop, err := executeFn(ctx)
		if err != nil {
			if len(isRecoverableError) == 0 || !isRecoverableError[0](err) {
				return err
			}
		} else if stop {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(waitTime):
		}
	}

	return ErrExecutionTimeout
}

func ExecuteCLICommand(binary string, args []string, workingDir string) (string, error) {
	var (
		stdErrBuffer bytes.Buffer
		stdOutBuffer bytes.Buffer
	)

	cmd := exec.Command(binary, args...)
	cmd.Stderr = &stdErrBuffer
	cmd.Stdout = &stdOutBuffer
	cmd.Dir = workingDir

	err := cmd.Run()

	if stdErrBuffer.Len() > 0 {
		return "", fmt.Errorf("error while executing command: %s", stdErrBuffer.String())
	} else if err != nil {
		return "", err
	}

	return stdOutBuffer.String(), nil
}

func WaitForAmount(
	ctx context.Context, receivedAmount *big.Int, getBalanceFn func(ctx context.Context) (*big.Int, error),
	options ...infracommon.RetryConfigOption,
) (*big.Int, error) {
	originalAmount, err := infracommon.ExecuteWithRetry(ctx, func(ctx context.Context) (*big.Int, error) {
		return getBalanceFn(ctx)
	})
	if err != nil {
		return nil, err
	}

	expectedBalance := originalAmount.Add(originalAmount, receivedAmount)

	return infracommon.ExecuteWithRetry(ctx, func(ctx context.Context) (*big.Int, error) {
		balance, err := getBalanceFn(ctx)
		if err != nil {
			return nil, err
		}

		if balance.Cmp(expectedBalance) < 0 {
			return balance, infracommon.ErrRetryTryAgain
		}

		return balance, nil
	}, append(
		[]infracommon.RetryConfigOption{
			infracommon.WithRetryCount(waitForAmountRetryCount),
			infracommon.WithRetryWaitTime(waitForAmountWaitTime),
		}, options...)...,
	)
}

func IsValidAddress(chainID string, addr string, chainIDConverter *ChainIDConverter) bool {
	switch {
	case chainIDConverter.IsEVMChainID(chainID):
		return ethcommon.IsHexAddress(addr)
	case chainIDConverter.IsCardanoChainID(chainID):
		cardanoAddr, err := cardanowallet.NewCardanoAddressFromString(addr)

		return err == nil && cardanoAddr.GetInfo().AddressType != cardanowallet.RewardAddress
	case chainIDConverter.IsSolanaChainID(chainID):
		return solanawallet.IsSolanaAddress(addr)
	case chainIDConverter.IsBitcoinChainID(chainID):
		network, ok := chainIDConverter.BitcoinNetworks[chainID]

		return ok && IsValidBitcoinAddress(addr, network)
	default:
		return false
	}
}

// IsValidSolanaReceiverAddress reports whether addr can receive a bridged payout on Solana.
// Off-curve addresses (PDAs) are rejected: the relayer refuses to build a batch for them,
// so accepting one would leave a signed batch that can never land.
func IsValidSolanaReceiverAddress(addr string) bool {
	return solanawallet.ValidateAddress(addr, false) == nil
}

func HTTPGet[T any](ctx context.Context, requestURL string) (t T, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return t, err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return t, err
	} else if resp.StatusCode != http.StatusOK {
		return t, fmt.Errorf("http status for %s code is %d", requestURL, resp.StatusCode)
	}

	resBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return t, err
	}

	var responseModel T

	err = json.Unmarshal(resBody, &responseModel)
	if err != nil {
		return t, err
	}

	return responseModel, nil
}

func PackNumbersToBytes[Slice ~[]T, T constraints.Integer | constraints.Float](nums Slice) []byte {
	var zero T

	buf := new(bytes.Buffer)
	// Preallocate needed bytes
	buf.Grow(len(nums) * int(unsafe.Sizeof(zero)))

	for _, v := range nums {
		_ = binary.Write(buf, binary.LittleEndian, v) // error can not be thrown
	}

	return buf.Bytes()
}

func UnpackNumbersToBytes[Slice ~[]T, T constraints.Integer | constraints.Float](packedBytes []byte) (Slice, error) {
	var value T

	buf := bytes.NewReader(packedBytes)
	sizeInBytes := int(unsafe.Sizeof(value))
	result := make([]T, len(packedBytes)/sizeInBytes)

	for i := range result {
		if err := binary.Read(buf, binary.LittleEndian, &value); err != nil {
			return nil, err
		}

		result[i] = value
	}

	return result, nil
}

func NumbersToString[Slice ~[]T, T constraints.Integer | constraints.Float](nums Slice) string {
	var sb strings.Builder

	for i, x := range nums {
		if i > 0 {
			sb.WriteString(", ")
		}

		sb.WriteString(fmt.Sprint(x))
	}

	return sb.String()
}

func ParseTxInfo(txRaw []byte, full bool) (indexer.TxInfo, error) {
	return gouroboros.ParseTxInfo(txRaw, full)
}

func FlattenMatrix[T any](matrix [][]T) (result []T) {
	for _, row := range matrix {
		result = append(result, row...)
	}

	return result
}

func LastN[T any](arr []T, n int) []T {
	if n < 0 {
		return nil
	}

	if len(arr) <= n {
		return arr
	}

	return arr[len(arr)-n:]
}
