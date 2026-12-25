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

	infracommon "github.com/Ethernal-Tech/cardano-infrastructure/common"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer/gouroboros"
	cardanowallet "github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	solanawallet "github.com/Ethernal-Tech/solana-infrastructure/wallet"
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

// ChainAmountToInternal converts an amount in a chain's own units (decimals) to the bridge's
// internal 18-decimal units. The conversion is always exact. decimals must be at most 18.
// A nil amount (an optional config value that is not set) stays nil.
func ChainAmountToInternal(amount *big.Int, decimals uint8) *big.Int {
	if amount == nil {
		return nil
	}

	return new(big.Int).Mul(amount, internalUnitsFactor(decimals))
}

// InternalToChainAmount converts an amount in the bridge's internal 18-decimal units to a chain's
// own units (decimals), rounding down like WeiToDfm. decimals must be at most 18.
func InternalToChainAmount(amount *big.Int, decimals uint8) *big.Int {
	return new(big.Int).Quo(amount, internalUnitsFactor(decimals))
}

func internalUnitsFactor(decimals uint8) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(WeiDecimals)-int64(decimals)), nil)
}

func LamportToWei(lamport *big.Int) *big.Int {
	wei := new(big.Int).Set(lamport)
	base := big.NewInt(10)

	return wei.Mul(wei, base.Exp(base, big.NewInt(WeiDecimals-LamportDecimals), nil))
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

// ExecuteCLICommandByExitCode runs binary and fails only when it cannot start or exits non-zero.
// Unlike ExecuteCLICommand, output on stderr alone is not an error: `solana program deploy`
// (Agave 4.x) always writes the buffer recovery phrase to stderr before deploying, also on
// success. On failure the error carries stderr; on success stdout is returned.
func ExecuteCLICommandByExitCode(binary string, args []string, workingDir string) (string, error) {
	var (
		stdErrBuffer bytes.Buffer
		stdOutBuffer bytes.Buffer
	)

	cmd := exec.Command(binary, args...)
	cmd.Stderr = &stdErrBuffer
	cmd.Stdout = &stdOutBuffer
	cmd.Dir = workingDir

	if err := cmd.Run(); err != nil {
		stdErr := strings.TrimSpace(stdErrBuffer.String())
		if stdErr == "" {
			return "", fmt.Errorf("error while executing command: %w", err)
		}

		return "", fmt.Errorf("error while executing command: %w: %s", err, stdErr)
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
