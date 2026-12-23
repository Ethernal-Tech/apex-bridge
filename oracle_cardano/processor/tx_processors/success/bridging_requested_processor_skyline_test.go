package successtxprocessors

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	brAddrManager "github.com/Ethernal-Tech/apex-bridge/bridging_addresses_manager"
	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/oracle_cardano/core"
	cChain "github.com/Ethernal-Tech/apex-bridge/oracle_common/chain"
	cCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cUtils "github.com/Ethernal-Tech/apex-bridge/oracle_common/utils"
	solanatx "github.com/Ethernal-Tech/apex-bridge/solana"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	"github.com/Ethernal-Tech/cardano-infrastructure/sendtx"
	"github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	goEthCommon "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestBridgingRequestedProcessorSkyline(t *testing.T) {
	const (
		utxoMinValue             = 1000000
		defaultMinFeeForBridging = 2000010
		minFeeForBridgingTokens  = 2000010
		minOperationFee          = 1000010
		feeAddrBridgingAmount    = uint64(1000005)
		primeBridgingAddr        = "addr_test1vq6xsx99frfepnsjuhzac48vl9s2lc9awkvfknkgs89srqqslj660"
		primeBridgingAddr2       = "addr_test1wrz24vv4tvfqsywkxn36rv5zagys2d7euafcgt50gmpgqpq4ju9uv"
		primeBridgingFeeAddr     = "addr_test1vqqj5apwf5npsmudw0ranypkj9jw98t25wk4h83jy5mwypswekttt"
		cardanoBridgingAddr      = "addr_test1wrz24vv4tvfqsywkxn36rv5zagys2d7euafcgt50gmpgqpq4ju9uv"
		cardanoBridgingFeeAddr   = "addr_test1wq5dw0g9mpmjy0xd6g58kncapdf6vgcka9el4llhzwy5vhqz80tcq"
		validTestAddress         = "addr_test1wrz24vv4tvfqsywkxn36rv5zagys2d7euafcgt50gmpgqpq4ju9uv"
		validPrimeTestAddress    = "addr_test1vq6xsx99frfepnsjuhzac48vl9s2lc9awkvfknkgs89srqqslj660"
		nexusBridgingAddr        = "0xA4d1233A67776575425Ab185f6a9251aa00fEA25"
		validNexusAddr           = "0xA4d1233A67776575425Ab185f6a9251aa00fEA26"
		nexusBridgingFeeAddr     = common.EthZeroAddr

		primeTreasuryAddress   = "addr_test1wrz24vv4tvfqsywkxn36rv6zagys2d7euafcgv50gmggqpq4ju9av"
		cardanoTreasuryAddress = "addr_test1wrz14vv5tvfqsywkxn36rv5zagys2dscuafcgt50wdpgqpq4juzuv"

		policyID    = "29f8873beb52e126f207a2dfd50f7cff556806b5b4cba9834a7b26a8"
		testChainID = "test"
	)

	primeCurrencyID := uint16(1)
	cardanoCurrencyID := uint16(2)
	nexusCurrencyID := uint16(3)
	primeWrappedTokenID := uint16(4)
	cardanoWrappedTokenID := uint16(5)
	usdtTokenID := uint16(6)

	wrappedTokenPrime, err := wallet.NewTokenWithFullName(
		fmt.Sprintf("%s.%s",
			policyID,
			hex.EncodeToString([]byte("wrappedAda"))), true,
	)
	require.NoError(t, err)

	wrappedTokenCardano, err := wallet.NewTokenWithFullName(
		fmt.Sprintf("%s.%s",
			policyID,
			hex.EncodeToString([]byte("wrappedApex"))), true,
	)
	require.NoError(t, err)

	usdtToken, err := wallet.NewTokenWithFullName(
		fmt.Sprintf("%s.%s",
			policyID,
			hex.EncodeToString([]byte("USDT"))), true,
	)
	require.NoError(t, err)

	maxAmountAllowedToBridgeDfm := uint64(100000000)
	maxTokenAmountAllowedToBridgeDfm := uint64(100000000)
	minColCoinsAllowedToBridgeDfm := uint64(100000)

	feeAddrBridgingAmountEvm := common.DfmToWei(big.NewInt(1000006))

	brAddrManagerMock := &brAddrManager.BridgingAddressesManagerMock{}
	brAddrManagerMock.On("GetAllPaymentAddresses", common.ChainIDIntPrime).Return([]string{primeBridgingAddr, primeBridgingAddr2}, nil)
	brAddrManagerMock.On("GetPaymentAddressFromIndex", common.ChainIDIntPrime, uint8(0)).Return(primeBridgingAddr, true)
	brAddrManagerMock.On("GetPaymentAddressFromIndex", common.ChainIDIntPrime, uint8(1)).Return(primeBridgingAddr2, true)
	brAddrManagerMock.On("GetPaymentAddressFromIndex", common.ChainIDIntCardano, uint8(0)).Return(cardanoBridgingAddr, true)
	brAddrManagerMock.On("GetFeeMultisigAddress", common.ChainIDIntPrime).Return(primeBridgingFeeAddr)
	brAddrManagerMock.On("GetAllPaymentAddresses", common.ChainIDIntCardano).Return([]string{cardanoBridgingAddr}, nil)
	brAddrManagerMock.On("GetFeeMultisigAddress", common.ChainIDIntCardano).Return(cardanoBridgingFeeAddr)

	getAppConfig := func(refundEnabled bool) *cCore.AppConfig {
		appConfig := &cCore.AppConfig{
			BridgingAddressesManager: brAddrManagerMock,
			CardanoChains: map[string]*cCore.CardanoChainConfig{
				common.ChainIDStrPrime: {
					CardanoChainConfig: cardanotx.CardanoChainConfig{
						NetworkID:     wallet.TestNetNetwork,
						UtxoMinAmount: utxoMinValue,
						DestinationChains: map[string]common.TokenPairs{
							common.ChainIDStrCardano: []common.TokenPair{
								{SourceTokenID: primeCurrencyID, DestinationTokenID: cardanoWrappedTokenID, TrackSourceToken: true, TrackDestinationToken: true},
								{SourceTokenID: primeWrappedTokenID, DestinationTokenID: cardanoCurrencyID, TrackSourceToken: true, TrackDestinationToken: true},
								{SourceTokenID: usdtTokenID, DestinationTokenID: usdtTokenID, TrackSourceToken: false, TrackDestinationToken: false},
							},
							common.ChainIDStrNexus: []common.TokenPair{
								{SourceTokenID: usdtTokenID, DestinationTokenID: usdtTokenID, TrackSourceToken: false, TrackDestinationToken: false},
								{SourceTokenID: primeWrappedTokenID, DestinationTokenID: primeWrappedTokenID, TrackSourceToken: false, TrackDestinationToken: false},
							},
						},
						Tokens: map[uint16]common.Token{
							primeCurrencyID:     {ChainSpecific: wallet.AdaTokenName, LockUnlock: true},
							primeWrappedTokenID: {ChainSpecific: wrappedTokenPrime.String(), LockUnlock: true, IsWrappedCurrency: true},
							usdtTokenID:         {ChainSpecific: usdtToken.String(), LockUnlock: false, IsWrappedCurrency: false},
						},
						DefaultMinFeeForBridging: defaultMinFeeForBridging,
						MinFeeForBridgingTokens:  minFeeForBridgingTokens,
					},
					MinOperationFee:            minOperationFee,
					TreasuryAddress:            primeTreasuryAddress,
					FeeAddrBridgingAmount:      feeAddrBridgingAmount,
					MinColCoinsAllowedToBridge: minColCoinsAllowedToBridgeDfm,
				},
				common.ChainIDStrCardano: {
					CardanoChainConfig: cardanotx.CardanoChainConfig{
						NetworkID:     wallet.TestNetNetwork,
						UtxoMinAmount: utxoMinValue,
						DestinationChains: map[string]common.TokenPairs{
							common.ChainIDStrPrime: []common.TokenPair{
								{SourceTokenID: cardanoCurrencyID, DestinationTokenID: primeWrappedTokenID, TrackSourceToken: true, TrackDestinationToken: true},
								{SourceTokenID: cardanoWrappedTokenID, DestinationTokenID: primeCurrencyID, TrackSourceToken: false, TrackDestinationToken: false},
							},
							common.ChainIDStrNexus: []common.TokenPair{
								{SourceTokenID: cardanoCurrencyID, DestinationTokenID: primeWrappedTokenID, TrackSourceToken: true, TrackDestinationToken: false},
							},
						},
						Tokens: map[uint16]common.Token{
							cardanoCurrencyID:     {ChainSpecific: wallet.AdaTokenName, LockUnlock: true},
							cardanoWrappedTokenID: {ChainSpecific: wrappedTokenCardano.String(), LockUnlock: true, IsWrappedCurrency: true},
							usdtTokenID:           {ChainSpecific: usdtToken.String(), LockUnlock: false, IsWrappedCurrency: false},
						},
						DefaultMinFeeForBridging: defaultMinFeeForBridging,
						MinFeeForBridgingTokens:  minFeeForBridgingTokens,
					},
					MinOperationFee:            minOperationFee,
					TreasuryAddress:            cardanoTreasuryAddress,
					FeeAddrBridgingAmount:      feeAddrBridgingAmount,
					MinColCoinsAllowedToBridge: minColCoinsAllowedToBridgeDfm,
				},
			},
			EthChains: map[string]*cCore.EthChainConfig{
				common.ChainIDStrNexus: {
					BridgingAddresses: cCore.EthBridgingAddresses{
						BridgingAddress: nexusBridgingAddr,
					},
					MinFeeForBridging:          common.DfmToWei(new(big.Int).SetUint64(minFeeForBridgingTokens)),
					FeeAddrBridgingAmount:      feeAddrBridgingAmountEvm,
					MinColCoinsAllowedToBridge: common.DfmToWei(new(big.Int).SetUint64(minColCoinsAllowedToBridgeDfm)),
					Tokens: map[uint16]common.Token{
						nexusCurrencyID:     {ChainSpecific: wallet.AdaTokenName, LockUnlock: true},
						usdtTokenID:         {ChainSpecific: "0x11", LockUnlock: false, IsWrappedCurrency: false},
						primeWrappedTokenID: {ChainSpecific: "0x22", LockUnlock: false, IsWrappedCurrency: false},
					},
				},
			},
			SolanaChains: map[string]*cCore.SolanaChainConfig{
				common.ChainIDStrSolana: {
					SolanaChainConfig: solanatx.SolanaChainConfig{
						Tokens: map[uint16]common.Token{
							cardanoCurrencyID: {ChainSpecific: wallet.AdaTokenName, LockUnlock: true},
						},
					},
				},
			},
			BridgingSettings: cCore.BridgingSettings{
				MaxReceiversPerBridgingRequest: 3,
				MaxAmountAllowedToBridge:       common.DfmToWei(new(big.Int).SetUint64(maxAmountAllowedToBridgeDfm)),
				MaxTokenAmountAllowedToBridge:  common.DfmToWei(new(big.Int).SetUint64(maxTokenAmountAllowedToBridgeDfm)),
			},
			RefundEnabled:    refundEnabled,
			ChainIDConverter: common.NewTestChainIDConverter(),
		}
		appConfig.FillOut()

		return appConfig
	}

	chainInfos := make(map[string]*cChain.CardanoChainInfo)

	for _, cc := range getAppConfig(false).CardanoChains {
		cc.OgmiosURL = mockOgmiosURL

		db := &cCore.ProtocolParamsDBMock{Params: protocolParameters, ExpiresAt: time.Now().UTC().Add(time.Hour)}

		info, err := cChain.NewCardanoChainInfo(context.Background(), cc, db, hclog.NewNullLogger())
		require.NoError(t, err)

		chainInfos[cc.ChainID] = info
	}

	t.Run("ValidateAndAddClaim empty tx", func(t *testing.T) {
		claims := &cCore.BridgeClaims{}

		appConfig := getAppConfig(false)

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{}
		refundRequestProcessorMock.On(
			"ValidateAndAddClaim", claims, &core.CardanoTx{}, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err := proc.ValidateAndAddClaim(claims, &core.CardanoTx{OriginChainID: common.ChainIDStrCardano}, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "failed to unmarshal metadata, err: EOF")
	})

	t.Run("ValidateAndAddClaim empty tx with refund", func(t *testing.T) {
		claims := &cCore.BridgeClaims{}

		appConfig := getAppConfig(true)

		cardanoTx := &core.CardanoTx{
			OriginChainID: common.ChainIDStrCardano,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig, mock.Anything, mock.Anything).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err := proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.NoError(t, err)
	})

	t.Run("ValidateAndAddClaim empty tx with refund err", func(t *testing.T) {
		claims := &cCore.BridgeClaims{}

		appConfig := getAppConfig(true)
		cardanoTx := &core.CardanoTx{
			OriginChainID: common.ChainIDStrCardano,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig, mock.Anything, mock.Anything).Return(
			fmt.Errorf("test err"))

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err := proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "test err")
	})

	t.Run("ValidateAndAddClaim irrelevant metadata", func(t *testing.T) {
		irrelevantMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BaseMetadata{
			BridgingTxType: common.BridgingTxTypeBatchExecution,
		})
		require.NoError(t, err)
		require.NotNil(t, irrelevantMetadata)

		claims := &cCore.BridgeClaims{}

		appConfig := getAppConfig(false)
		cardanoTx := &core.CardanoTx{
			OriginChainID: common.ChainIDStrCardano,
			Tx: indexer.Tx{
				Metadata: irrelevantMetadata,
			},
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig, mock.Anything, mock.Anything).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "ValidateAndAddClaim called for irrelevant tx")
	})

	t.Run("ValidateAndAddClaim irrelevant metadata with refund", func(t *testing.T) {
		irrelevantMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BaseMetadata{
			BridgingTxType: common.BridgingTxTypeBatchExecution,
		})
		require.NoError(t, err)
		require.NotNil(t, irrelevantMetadata)

		claims := &cCore.BridgeClaims{}
		cardanoTx := &core.CardanoTx{
			OriginChainID: common.ChainIDStrCardano,
			Tx: indexer.Tx{
				Metadata: irrelevantMetadata,
			},
		}

		appConfig := getAppConfig(true)

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig, mock.Anything, mock.Anything).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		refundRequestProcessorMock.On("ValidateAndAddClaim", claims, cardanoTx, appConfig).Return(nil)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.NoError(t, err)
	})

	t.Run("ValidateAndAddClaim insufficient metadata", func(t *testing.T) {
		relevantButNotFullMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BaseMetadata{
			BridgingTxType: common.BridgingTxTypeBridgingRequest,
		})
		require.NoError(t, err)
		require.NotNil(t, relevantButNotFullMetadata)

		claims := &cCore.BridgeClaims{}

		cardanoTx := &core.CardanoTx{
			OriginChainID: common.ChainIDStrCardano,
			Tx: indexer.Tx{
				Metadata: relevantButNotFullMetadata,
			},
		}

		appConfig := getAppConfig(false)
		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig, mock.Anything, mock.Anything).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "validation failed for tx")
	})

	t.Run("ValidateAndAddClaim - invalid destination chain", func(t *testing.T) {
		transactionDirectionNotSupportedMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: "invalid",
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       []sendtx.BridgingRequestMetadataTransaction{},
		})
		require.NoError(t, err)
		require.NotNil(t, transactionDirectionNotSupportedMetadata)

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: "addr1", Amount: 1},
			{Address: "addr2", Amount: 2},
			{Address: primeBridgingAddr, Amount: 3},
			{Address: primeBridgingFeeAddr, Amount: 4},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: transactionDirectionNotSupportedMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: common.ChainIDStrCardano,
		}

		appConfig := getAppConfig(false)
		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "unsupported chain id found in tx")
	})

	t.Run("ValidateAndAddClaim destination chain not registered", func(t *testing.T) {
		destinationChainNonRegisteredMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: testChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       []sendtx.BridgingRequestMetadataTransaction{},
		})
		require.NoError(t, err)
		require.NotNil(t, destinationChainNonRegisteredMetadata)

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: "addr1", Amount: 1},
			{Address: "addr2", Amount: 2},
			{Address: primeBridgingAddr, Amount: 3},
			{Address: primeBridgingFeeAddr, Amount: 4},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: destinationChainNonRegisteredMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: common.ChainIDStrPrime,
		}

		appConfig := getAppConfig(false)
		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "unsupported chain id found in tx")
	})

	t.Run("ValidateAndAddClaim unsupported chain id found in tx", func(t *testing.T) {
		destinationChainNonRegisteredMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrPrime,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       []sendtx.BridgingRequestMetadataTransaction{},
		})
		require.NoError(t, err)
		require.NotNil(t, destinationChainNonRegisteredMetadata)

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: "addr1", Amount: 1},
			{Address: "addr2", Amount: 2},
			{Address: primeBridgingAddr, Amount: 3},
			{Address: primeBridgingFeeAddr, Amount: 4},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: destinationChainNonRegisteredMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: testChainID,
		}

		appConfig := getAppConfig(false)
		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "unsupported chain id found in tx")
	})

	t.Run("ValidateAndAddClaim multisig native token mismatch", func(t *testing.T) {
		destinationChainNonRegisteredMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrPrime,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{
					Address: common.SplitString(primeBridgingFeeAddr, 40),
					Amount:  minFeeForBridgingTokens * 2,
					TokenID: cardanoCurrencyID,
				},
			},
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, destinationChainNonRegisteredMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrCardano

		multisigToken := indexer.TokenAmount{
			PolicyID: wrappedTokenCardano.PolicyID,
			Name:     wrappedTokenCardano.Name,
			Amount:   55,
		}

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: cardanoBridgingAddr,
				Amount:  1,
				Tokens:  []indexer.TokenAmount{multisigToken},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: destinationChainNonRegisteredMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "multisig native token")
		require.ErrorContains(t, err, "amount mismatch: expected 0 but got")
		require.ErrorContains(t, err, multisigToken.TokenName())
	})

	t.Run("ValidateAndAddClaim less than minOperationFee", func(t *testing.T) {
		destinationChainNonRegisteredMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       []sendtx.BridgingRequestMetadataTransaction{},
		})
		require.NoError(t, err)
		require.NotNil(t, destinationChainNonRegisteredMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: 1},
			{Address: appConfig.CardanoChains[srcChain].TreasuryAddress, Amount: minOperationFee},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: destinationChainNonRegisteredMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: destinationChainNonRegisteredMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "operation fee in metadata receivers is less than minimum")
	})

	t.Run("ValidateAndAddClaim multiple bridging addresses", func(t *testing.T) {
		destinationChainNonRegisteredMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       []sendtx.BridgingRequestMetadataTransaction{},
		})
		require.NoError(t, err)
		require.NotNil(t, destinationChainNonRegisteredMetadata)

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: 1},
			{Address: primeBridgingAddr2, Amount: 2},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: destinationChainNonRegisteredMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: common.ChainIDStrPrime,
		}

		appConfig := getAppConfig(false)
		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: destinationChainNonRegisteredMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: common.ChainIDStrPrime,
		}, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "found multiple tx outputs to the bridging addresses on prime")
	})

	t.Run("ValidateAndAddClaim no bridging addrs in outputs", func(t *testing.T) {
		multipleUtxosToBridgingAddrMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       []sendtx.BridgingRequestMetadataTransaction{},
		})
		require.NoError(t, err)
		require.NotNil(t, multipleUtxosToBridgingAddrMetadata)

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: "addr1", Amount: 1},
			{Address: "addr2", Amount: 2},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: multipleUtxosToBridgingAddrMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: common.ChainIDStrPrime,
		}

		appConfig := getAppConfig(false)
		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, fmt.Sprintf("none of bridging addresses on %s", common.ChainIDStrPrime))
	})

	t.Run("ValidateAndAddClaim no treasury addrs in outputs", func(t *testing.T) {
		metadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       []sendtx.BridgingRequestMetadataTransaction{},
		})
		require.NoError(t, err)
		require.NotNil(t, metadata)

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: 1},
			{Address: "addr2", Amount: 2},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: metadata,
				Outputs:  txOutputs,
			},
			OriginChainID: common.ChainIDStrPrime,
		}

		appConfig := getAppConfig(false)
		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "treasury output amount 0 is less than minimum operation fee")
	})

	t.Run("ValidateAndAddClaim treasury addrs amount less than min in outputs", func(t *testing.T) {
		metadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       []sendtx.BridgingRequestMetadataTransaction{},
		})
		require.NoError(t, err)
		require.NotNil(t, metadata)

		appConfig := getAppConfig(false)

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: 1},
			{Address: appConfig.CardanoChains[common.ChainIDStrPrime].TreasuryAddress, Amount: 2},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: metadata,
				Outputs:  txOutputs,
			},
			OriginChainID: common.ChainIDStrPrime,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "treasury output amount")
	})

	t.Run("ValidateAndAddClaim multiple utxos to different bridging addr", func(t *testing.T) {
		multipleUtxosToBridgingAddrMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       []sendtx.BridgingRequestMetadataTransaction{},
		})
		require.NoError(t, err)
		require.NotNil(t, multipleUtxosToBridgingAddrMetadata)

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: 1},
			{Address: primeBridgingAddr, Amount: 2},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: multipleUtxosToBridgingAddrMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: common.ChainIDStrPrime,
		}

		appConfig := getAppConfig(false)
		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "found multiple tx outputs to the bridging address")
	})

	t.Run("ValidateAndAddClaim operation fee mismatch", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: common.SplitString(cardanoBridgingFeeAddr, 40),
				Amount:  minFeeForBridgingTokens * 2,
				TokenID: primeCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				TokenID: primeWrappedTokenID,
				Amount:  utxoMinValue,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee + 1,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  minFeeForBridgingTokens * 2,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     wrappedTokenPrime.Name,
						Amount:   utxoMinValue,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, fmt.Sprintf("treasury utxo amount %d does not match operation fee %d in metadata",
			minOperationFee, minOperationFee+1))
	})

	t.Run("ValidateAndAddClaim unknown tokens", func(t *testing.T) {
		metadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       []sendtx.BridgingRequestMetadataTransaction{},
		})
		require.NoError(t, err)
		require.NotNil(t, metadata)

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: 1, Tokens: []indexer.TokenAmount{
				{
					PolicyID: policyID,
					Name:     wrappedTokenPrime.Name,
					Amount:   utxoMinValue,
				},
				{
					PolicyID: "111",
					Name:     "222",
					Amount:   utxoMinValue,
				},
			}},
		}

		tx := indexer.Tx{
			Metadata: metadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: common.ChainIDStrPrime,
		}

		appConfig := getAppConfig(false)
		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "unknown tokens")
	})

	t.Run("ValidateAndAddClaim unknown tokens 2", func(t *testing.T) {
		appConfig := getAppConfig(false)

		metadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       []sendtx.BridgingRequestMetadataTransaction{},
		})
		require.NoError(t, err)
		require.NotNil(t, metadata)

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: 1, Tokens: []indexer.TokenAmount{
				{
					PolicyID: policyID,
					Name:     wrappedTokenCardano.Name,
					Amount:   utxoMinValue,
				},
			}},
		}
		proc := NewSkylineBridgingRequestedProcessor(
			&RefundDisabledProcessorImpl{},
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: metadata,
				Outputs:  txOutputs,
			},
			OriginChainID: common.ChainIDStrPrime,
		}, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "with some unknown tokens")
	})

	t.Run("ValidateAndAddClaim number of receivers greater than maximum allowed", func(t *testing.T) {
		feeAddrNotInReceiversMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{Address: sendtx.AddrToMetaDataAddr(cardanoBridgingFeeAddr), Amount: 2},
				{Address: sendtx.AddrToMetaDataAddr(cardanoBridgingFeeAddr), Amount: 2},
				{Address: sendtx.AddrToMetaDataAddr(cardanoBridgingFeeAddr), Amount: 2},
				{Address: sendtx.AddrToMetaDataAddr(cardanoBridgingFeeAddr), Amount: 2},
			},
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, feeAddrNotInReceiversMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: 1},
			{Address: appConfig.CardanoChains[srcChain].TreasuryAddress, Amount: minOperationFee},
		}

		tx := indexer.Tx{
			Metadata: feeAddrNotInReceiversMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "number of receivers in metadata greater than maximum allowed")
	})

	t.Run("ValidateAndAddClaim number of receivers greater than maximum allowed for solana", func(t *testing.T) {
		feeAddrNotInReceiversMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrSolana,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{Address: sendtx.AddrToMetaDataAddr(cardanoBridgingFeeAddr), Amount: 2},
				{Address: sendtx.AddrToMetaDataAddr(cardanoBridgingFeeAddr), Amount: 2},
			},
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, feeAddrNotInReceiversMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: 1},
			{Address: appConfig.CardanoChains[srcChain].TreasuryAddress, Amount: minOperationFee},
		}

		tx := indexer.Tx{
			Metadata: feeAddrNotInReceiversMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "solana destination chain does not support multiple receivers")
	})

	//nolint:dupl
	t.Run("ValidateAndAddClaim fee amount is too low - default", func(t *testing.T) {
		feeAddrNotInReceiversMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{
					Address: sendtx.AddrToMetaDataAddr(validTestAddress),
					Amount:  utxoMinValue,
					TokenID: primeCurrencyID,
				},
			},
			BridgingFee:  defaultMinFeeForBridging - 2,
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, feeAddrNotInReceiversMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  utxoMinValue + 2_000_000 + (defaultMinFeeForBridging-1)*2,
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		tx := indexer.Tx{
			Metadata: feeAddrNotInReceiversMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "bridging fee in metadata receivers is less than minimum")
	})

	//nolint:dupl
	t.Run("ValidateAndAddClaim fee amount is too low - tokens", func(t *testing.T) {
		feeAddrNotInReceiversMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{
					Address: sendtx.AddrToMetaDataAddr(validTestAddress),
					Amount:  utxoMinValue,
					TokenID: primeWrappedTokenID,
				},
			},
			BridgingFee:  minFeeForBridgingTokens - 2,
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, feeAddrNotInReceiversMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  utxoMinValue + 2_000_000 + (minFeeForBridgingTokens-1)*2,
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		tx := indexer.Tx{
			Metadata: feeAddrNotInReceiversMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "bridging fee in metadata receivers is less than minimum")
	})

	t.Run("ValidateAndAddClaim fee amount is specified in receivers", func(t *testing.T) {
		metadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{
					Address: sendtx.AddrToMetaDataAddr(validTestAddress),
					Amount:  utxoMinValue,
					TokenID: primeCurrencyID,
				},
				{
					Address: common.SplitString(cardanoBridgingFeeAddr, 40),
					Amount:  defaultMinFeeForBridging * 2,
					TokenID: primeCurrencyID,
				},
			},
			BridgingFee:  200,
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, metadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  utxoMinValue + defaultMinFeeForBridging*2 + 200,
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Metadata: metadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.NoError(t, err)
	})

	t.Run("ValidateAndAddClaim fee address aliases", func(t *testing.T) {
		destinations := []struct {
			chainID    string
			feeAddress string
			feeAmount  *big.Int
		}{
			{common.ChainIDStrPrime, primeBridgingFeeAddr, common.DfmToWei(new(big.Int).SetUint64(feeAddrBridgingAmount))},
			{common.ChainIDStrNexus, common.EthZeroAddr, feeAddrBridgingAmountEvm},
			{common.ChainIDStrSolana, common.EthZeroAddr, common.LamportToWei(big.NewInt(9))},
		}

		for _, destination := range destinations {
			t.Run(destination.chainID, func(t *testing.T) {
				aliases := map[string][]string{
					"canonical":    common.SplitString(destination.feeAddress, 20),
					"uppercase":    common.SplitString(strings.ToUpper(destination.feeAddress), 20),
					"split prefix": {"0", "X", strings.TrimPrefix(destination.feeAddress, "0x")},
				}
				if destination.feeAddress == common.EthZeroAddr {
					aliases["without prefix"] = []string{strings.TrimPrefix(destination.feeAddress, "0x")}
				}

				for name, address := range aliases {
					t.Run(name, func(t *testing.T) {
						appConfig := getAppConfig(false)
						appConfig.CardanoChains[common.ChainIDStrCardano].DestinationChains[common.ChainIDStrSolana] = common.TokenPairs{
							{SourceTokenID: cardanoCurrencyID, DestinationTokenID: cardanoCurrencyID, TrackSourceToken: true, TrackDestinationToken: true},
						}
						appConfig.SolanaChains[common.ChainIDStrSolana].FeeAddrBridgingAmount = 9

						const deposit = utxoMinValue + defaultMinFeeForBridging

						metadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
							BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
							DestinationChainID: destination.chainID,
							Transactions: []sendtx.BridgingRequestMetadataTransaction{
								{Address: address, Amount: deposit, TokenID: cardanoCurrencyID},
							},
							OperationFee: minOperationFee,
						})
						require.NoError(t, err)

						tx := &core.CardanoTx{
							OriginChainID: common.ChainIDStrCardano,
							Tx: indexer.Tx{
								Metadata: metadata,
								Outputs: []*indexer.TxOutput{
									{Address: cardanoBridgingAddr, Amount: deposit},
									{Address: cardanoTreasuryAddress, Amount: minOperationFee},
								},
							},
						}
						claims := &cCore.BridgeClaims{}
						proc := NewSkylineBridgingRequestedProcessor(NewRefundDisabledProcessor(), hclog.NewNullLogger(), chainInfos, nil)

						require.NoError(t, proc.ValidateAndAddClaim(claims, tx, appConfig))
						require.Len(t, claims.BridgingRequestClaims, 1)

						claim := claims.BridgingRequestClaims[0]
						require.Equal(t, []cCore.BridgingRequestReceiver{{
							DestinationAddress: destination.feeAddress,
							Amount:             destination.feeAmount,
							AmountWrapped:      big.NewInt(0),
							TokenId:            0,
						}}, claim.Receivers)
						require.Equal(t, common.DfmToWei(big.NewInt(deposit)), claim.NativeCurrencyAmountSource)
						require.Equal(t, destination.feeAmount, claim.NativeCurrencyAmountDestination)
						require.Zero(t, claim.WrappedTokenAmountSource.Sign())
						require.Zero(t, claim.WrappedTokenAmountDestination.Sign())
					})
				}
			})
		}
	})

	//nolint:dupl
	t.Run("ValidateAndAddClaim utxo value below minimum in receivers in metadata", func(t *testing.T) {
		tokensOnSrc := []uint16{primeCurrencyID, primeWrappedTokenID}

		for _, tokenOnSrc := range tokensOnSrc {
			utxoValueBelowMinInReceiversMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
				BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
				DestinationChainID: common.ChainIDStrCardano,
				SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
				Transactions: []sendtx.BridgingRequestMetadataTransaction{
					{Address: sendtx.AddrToMetaDataAddr(validTestAddress), Amount: 2, TokenID: tokenOnSrc},
				},
				OperationFee: minOperationFee,
			})
			require.NoError(t, err)
			require.NotNil(t, utxoValueBelowMinInReceiversMetadata)

			appConfig := getAppConfig(false)

			srcChain := common.ChainIDStrPrime

			claims := &cCore.BridgeClaims{}
			txOutputs := []*indexer.TxOutput{
				{Address: primeBridgingAddr, Amount: utxoMinValue},
				{Address: appConfig.CardanoChains[srcChain].TreasuryAddress, Amount: minOperationFee},
			}

			tx := indexer.Tx{
				Metadata: utxoValueBelowMinInReceiversMetadata,
				Outputs:  txOutputs,
			}

			cardanoTx := &core.CardanoTx{
				Tx:            tx,
				OriginChainID: srcChain,
			}

			refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
				SuccessProc: &core.CardanoTxSuccessProcessorMock{},
			}
			refundRequestProcessorMock.On(
				"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
			refundRequestProcessorMock.On(
				"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

			proc := NewSkylineBridgingRequestedProcessor(
				refundRequestProcessorMock,
				hclog.NewNullLogger(),
				chainInfos,
				nil,
			)

			err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
			require.Error(t, err)
			require.ErrorContains(t, err, "found an utxo value below minimum value in metadata receivers")
		}
	})

	//nolint:dupl
	t.Run("ValidateAndAddClaim - eth destination - utxo value below minimum in receivers in metadata", func(t *testing.T) {
		utxoValueBelowMinInReceiversMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrNexus,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{Address: sendtx.AddrToMetaDataAddr(validNexusAddr), Amount: 2, TokenID: cardanoCurrencyID},
			},
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, utxoValueBelowMinInReceiversMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrCardano

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: cardanoBridgingAddr, Amount: utxoMinValue},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		tx := indexer.Tx{
			Metadata: utxoValueBelowMinInReceiversMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "found an utxo value below minimum value in metadata receivers")
	})

	//nolint:dupl
	t.Run("ValidateAndAddClaim invalid receiver addr in metadata 1", func(t *testing.T) {
		invalidAddrInReceiversMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{
					Address: sendtx.AddrToMetaDataAddr(cardanoBridgingFeeAddr),
					Amount:  utxoMinValue,
					TokenID: primeCurrencyID,
				},
				{
					Address: sendtx.AddrToMetaDataAddr("addr_test1vq6xsx99frfepnsjuhzac48vl9s2lc9awkvfknkgs89srqqslj661"),
					Amount:  utxoMinValue,
					TokenID: primeCurrencyID,
				},
			},
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, invalidAddrInReceiversMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: utxoMinValue},
			{Address: appConfig.CardanoChains[srcChain].TreasuryAddress, Amount: minOperationFee},
		}

		tx := indexer.Tx{
			Metadata: invalidAddrInReceiversMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "found an invalid receiver addr in metadata")
	})

	t.Run("ValidateAndAddClaim byron receiver addr in metadata", func(t *testing.T) {
		for _, byronAddr := range getByronAddresses(t) {
			byronAddrInReceiversMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
				BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
				DestinationChainID: common.ChainIDStrCardano,
				SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
				Transactions: []sendtx.BridgingRequestMetadataTransaction{
					{
						Address: sendtx.AddrToMetaDataAddr(cardanoBridgingFeeAddr),
						Amount:  utxoMinValue,
						TokenID: primeCurrencyID,
					},
					{
						Address: sendtx.AddrToMetaDataAddr(byronAddr),
						Amount:  utxoMinValue,
						TokenID: primeCurrencyID,
					},
				},
				OperationFee: minOperationFee,
			})
			require.NoError(t, err)

			appConfig := getAppConfig(false)

			srcChain := common.ChainIDStrPrime

			claims := &cCore.BridgeClaims{}
			cardanoTx := &core.CardanoTx{
				Tx: indexer.Tx{
					Metadata: byronAddrInReceiversMetadata,
					Outputs: []*indexer.TxOutput{
						{Address: primeBridgingAddr, Amount: utxoMinValue},
						{Address: appConfig.CardanoChains[srcChain].TreasuryAddress, Amount: minOperationFee},
					},
				},
				OriginChainID: srcChain,
			}

			refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
				SuccessProc: &core.CardanoTxSuccessProcessorMock{},
			}
			refundRequestProcessorMock.On(
				"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
			refundRequestProcessorMock.On(
				"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

			proc := NewSkylineBridgingRequestedProcessor(
				refundRequestProcessorMock,
				hclog.NewNullLogger(),
				chainInfos,
				nil,
			)

			err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
			require.ErrorContains(t, err, "found an invalid receiver addr in metadata")
		}
	})

	t.Run("ValidateAndAddClaim NUL in metadata strings", func(t *testing.T) {
		// Go strings do not end at NUL the way C strings do, so the oracle reads every
		// variant byte for byte, as the ledger does. Each base request is bridged as is,
		// so whatever stops a variant is the NUL alone.
		type baseRequest struct {
			name         string
			srcChain     string
			destChain    string
			bridgingAddr string
			currencyID   uint16
			senderAddr   string
			receiverAddr string
			feeAddr      string
			feeAddrMeta  []string
		}

		bases := []baseRequest{
			{
				name:         "cardano destination",
				srcChain:     common.ChainIDStrPrime,
				destChain:    common.ChainIDStrCardano,
				bridgingAddr: primeBridgingAddr,
				currencyID:   primeCurrencyID,
				senderAddr:   validPrimeTestAddress,
				receiverAddr: validTestAddress,
				feeAddr:      cardanoBridgingFeeAddr,
				feeAddrMeta:  sendtx.AddrToMetaDataAddr(cardanoBridgingFeeAddr),
			},
			{
				name:         "eth destination",
				srcChain:     common.ChainIDStrCardano,
				destChain:    common.ChainIDStrNexus,
				bridgingAddr: cardanoBridgingAddr,
				currencyID:   cardanoCurrencyID,
				senderAddr:   validTestAddress,
				receiverAddr: validNexusAddr,
				feeAddr:      nexusBridgingFeeAddr,
				feeAddrMeta:  []string{nexusBridgingFeeAddr},
			},
		}

		getMetadata := func(base baseRequest) common.BridgingRequestMetadata {
			return common.BridgingRequestMetadata{
				BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
				DestinationChainID: base.destChain,
				SenderAddr:         sendtx.AddrToMetaDataAddr(base.senderAddr),
				Transactions: []sendtx.BridgingRequestMetadataTransaction{
					{Address: base.feeAddrMeta, Amount: minFeeForBridgingTokens, TokenID: base.currencyID},
					{Address: sendtx.AddrToMetaDataAddr(base.receiverAddr), Amount: utxoMinValue, TokenID: base.currencyID},
				},
				OperationFee: minOperationFee,
			}
		}

		validateAndAddClaim := func(
			t *testing.T, base baseRequest, metadata common.BridgingRequestMetadata,
		) (*cCore.BridgeClaims, *core.CardanoTxSuccessRefundProcessorMock) {
			t.Helper()

			rawMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, metadata)
			require.NoError(t, err)

			appConfig := getAppConfig(true)
			claims := &cCore.BridgeClaims{}
			cardanoTx := &core.CardanoTx{
				Tx: indexer.Tx{
					Metadata: rawMetadata,
					Outputs: []*indexer.TxOutput{
						{Address: base.bridgingAddr, Amount: utxoMinValue + minFeeForBridgingTokens},
						{Address: appConfig.CardanoChains[base.srcChain].TreasuryAddress, Amount: minOperationFee},
					},
				},
				OriginChainID: base.srcChain,
			}

			refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
				SuccessProc: &core.CardanoTxSuccessProcessorMock{},
			}
			refundRequestProcessorMock.On(
				"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)
			refundRequestProcessorMock.On(
				"HandleBridgingProcessorError", claims, cardanoTx, appConfig, mock.Anything, mock.Anything).Return(nil)

			proc := NewSkylineBridgingRequestedProcessor(
				refundRequestProcessorMock,
				hclog.NewNullLogger(),
				chainInfos,
				nil,
			)

			require.NoError(t, proc.ValidateAndAddClaim(claims, cardanoTx, appConfig))

			for _, claim := range claims.BridgingRequestClaims {
				for _, receiver := range claim.Receivers {
					require.NotContains(t, receiver.DestinationAddress, "\x00")
				}
			}

			return claims, refundRequestProcessorMock
		}

		for _, base := range bases {
			t.Run(base.name, func(t *testing.T) {
				claims, refundRequestProcessorMock := validateAndAddClaim(t, base, getMetadata(base))
				require.Len(t, claims.BridgingRequestClaims, 1)
				refundRequestProcessorMock.AssertNotCalled(t, "HandleBridgingProcessorError",
					mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)

				type mutation struct {
					name   string
					reason string
					mutate func(*common.BridgingRequestMetadata)
				}

				var mutations []mutation

				for variant, value := range withNUL(string(common.BridgingTxTypeBridgingRequest)) {
					mutations = append(mutations, mutation{"tx type " + variant, "irrelevant tx",
						func(m *common.BridgingRequestMetadata) {
							m.BridgingTxType = sendtx.BridgingRequestType(value)
						}})
				}

				for variant, value := range withNUL(base.destChain) {
					mutations = append(mutations, mutation{"destination chain " + variant, "unsupported chain id",
						func(m *common.BridgingRequestMetadata) {
							m.DestinationChainID = value
						}})
				}

				for variant, value := range metadataAddrWithNUL(base.receiverAddr) {
					mutations = append(mutations, mutation{"receiver address " + variant, "receiver addr in metadata",
						func(m *common.BridgingRequestMetadata) {
							m.Transactions[1].Address = value
						}})
				}

				// with a NUL the fee address is an ordinary receiver, and an invalid one. The fee
				// falls under the minimum too, so the reason shows which check stopped it.
				for variant, value := range metadataAddrWithNUL(base.feeAddr) {
					mutations = append(mutations, mutation{"fee address " + variant, "receiver addr in metadata",
						func(m *common.BridgingRequestMetadata) {
							m.Transactions[0].Address = value
						}})
				}

				for _, mut := range mutations {
					t.Run(mut.name, func(t *testing.T) {
						metadata := getMetadata(base)
						mut.mutate(&metadata)

						claims, refundRequestProcessorMock := validateAndAddClaim(t, base, metadata)
						require.Empty(t, claims.BridgingRequestClaims)
						refundRequestProcessorMock.AssertNumberOfCalls(t, "HandleBridgingProcessorError", 1)

						args := refundRequestProcessorMock.Calls[len(refundRequestProcessorMock.Calls)-1].Arguments
						reason := args.String(4)

						if err := args.Error(3); err != nil {
							reason += ": " + err.Error()
						}

						require.Contains(t, reason, mut.reason)
					})
				}

				// the sender is only read to pay a refund, which rejects a NUL in it
				for variant, value := range metadataAddrWithNUL(base.senderAddr) {
					t.Run("sender address "+variant, func(t *testing.T) {
						metadata := getMetadata(base)
						metadata.SenderAddr = value

						claims, _ := validateAndAddClaim(t, base, metadata)
						require.Len(t, claims.BridgingRequestClaims, 1)
					})
				}
			})
		}

		t.Run("solana receiver address", func(t *testing.T) {
			// no token pair bridges to solana in this config, so check the validator
			// validateReceiverSolana relies on directly
			const solanaAddr = "So11111111111111111111111111111111111111112"

			require.True(t, common.IsValidSolanaReceiverAddress(solanaAddr))

			for variant, value := range metadataAddrWithNUL(solanaAddr) {
				require.False(t, common.IsValidSolanaReceiverAddress(strings.Join(value, "")), variant)
			}
		})
	})

	//nolint:dupl
	t.Run("ValidateAndAddClaim invalid receiver addr in metadata 2", func(t *testing.T) {
		invalidAddrInReceiversMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{
					Address: sendtx.AddrToMetaDataAddr(cardanoBridgingFeeAddr),
					Amount:  utxoMinValue,
					TokenID: primeCurrencyID,
				},
				{
					Address: sendtx.AddrToMetaDataAddr("stake_test1urrzuuwrq6lfq82y9u642qzcwvkljshn0743hs0rpd5wz8s2pe23d"),
					Amount:  utxoMinValue,
					TokenID: primeCurrencyID,
				},
			},
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, invalidAddrInReceiversMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: utxoMinValue},
			{Address: appConfig.CardanoChains[srcChain].TreasuryAddress, Amount: minOperationFee},
		}

		tx := indexer.Tx{
			Metadata: invalidAddrInReceiversMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "found an invalid receiver addr in metadata")
	})

	//nolint:dupl
	t.Run("ValidateAndAddClaim invalid eth receiver addr in metadata", func(t *testing.T) {
		invalidAddrInReceiversMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrNexus,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{
					Address: sendtx.AddrToMetaDataAddr(nexusBridgingFeeAddr),
					Amount:  utxoMinValue,
					TokenID: primeCurrencyID,
				},
				{
					Address: sendtx.AddrToMetaDataAddr("0x1234"),
					Amount:  utxoMinValue,
					TokenID: primeWrappedTokenID,
				},
			},
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, invalidAddrInReceiversMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: utxoMinValue},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		tx := indexer.Tx{
			Metadata: invalidAddrInReceiversMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "found an invalid eth receiver addr in metadata")
	})

	//nolint:dupl
	t.Run("ValidateAndAddClaim - eth fee receiver metadata invalid", func(t *testing.T) {
		invalidAddrInReceiversMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrNexus,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{
					Address: sendtx.AddrToMetaDataAddr(nexusBridgingFeeAddr),
					Amount:  utxoMinValue,
					TokenID: primeWrappedTokenID,
				},
				{
					Address: sendtx.AddrToMetaDataAddr("0x1234"),
					Amount:  utxoMinValue,
					TokenID: primeWrappedTokenID,
				},
			},
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, invalidAddrInReceiversMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: utxoMinValue},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		tx := indexer.Tx{
			Metadata: invalidAddrInReceiversMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "fee receiver metadata invalid")
	})

	t.Run("ValidateAndAddClaim - non-wrapped tokens - amount less than min allowed", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: common.SplitString(cardanoBridgingFeeAddr, 40),
				Amount:  minFeeForBridgingTokens * 2,
				TokenID: primeCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				Amount:  minColCoinsAllowedToBridgeDfm - 1,
				TokenID: usdtTokenID,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  minOperationFee + minFeeForBridgingTokens*2,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     wrappedTokenPrime.Name,
						Amount:   utxoMinValue,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, fmt.Sprintf("receiver amount of token with ID %d too low", usdtTokenID))
	})

	t.Run("ValidateAndAddClaim - non-wrapped tokens with eth destination - amount less than min allowed", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrNexus

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: common.SplitString(nexusBridgingFeeAddr, 40),
				Amount:  minFeeForBridgingTokens * 2,
				TokenID: primeCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validNexusAddr),
				Amount:  minColCoinsAllowedToBridgeDfm - 1,
				TokenID: usdtTokenID,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  minOperationFee + minFeeForBridgingTokens*2,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     "USDT",
						Amount:   utxoMinValue,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, fmt.Sprintf("receiver amount of token with ID %d too low", usdtTokenID))
	})

	t.Run("ValidateAndAddClaim - non-wrapped token - amount mismatch", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: common.SplitString(cardanoBridgingFeeAddr, 40),
				Amount:  minFeeForBridgingTokens * 2,
				TokenID: primeCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				Amount:  minColCoinsAllowedToBridgeDfm,
				TokenID: usdtTokenID,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  minOperationFee + minFeeForBridgingTokens*2,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     wrappedTokenPrime.Name,
						Amount:   utxoMinValue,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, fmt.Sprintf("multisig native token with ID: %d amount mismatch", usdtTokenID))
	})

	t.Run("ValidateAndAddClaim - non-wrapped token - amount greater than max allowed", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: common.SplitString(cardanoBridgingFeeAddr, 40),
				Amount:  minFeeForBridgingTokens * 2,
				TokenID: primeCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				Amount:  maxTokenAmountAllowedToBridgeDfm + 1,
				TokenID: usdtTokenID,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  minOperationFee + minFeeForBridgingTokens*2,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     "USDT",
						Amount:   maxTokenAmountAllowedToBridgeDfm + 1,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "greater than maximum allowed")
	})

	t.Run("ValidateAndAddClaim receivers amounts and multisig amount missmatch less", func(t *testing.T) {
		invalidAddrInReceiversMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{
					Address: sendtx.AddrToMetaDataAddr(cardanoBridgingFeeAddr),
					Amount:  defaultMinFeeForBridging * 2,
					TokenID: primeCurrencyID,
				},
				{
					Address: sendtx.AddrToMetaDataAddr(validTestAddress),
					Amount:  utxoMinValue,
					TokenID: primeCurrencyID,
				},
			},
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, invalidAddrInReceiversMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: utxoMinValue + 1},
			{Address: appConfig.CardanoChains[srcChain].TreasuryAddress, Amount: minOperationFee},
		}

		tx := indexer.Tx{
			Metadata: invalidAddrInReceiversMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "multisig amount is not equal to sum of receiver amounts+fee")
	})

	t.Run("ValidateAndAddClaim receivers amounts and multisig amount missmatch more", func(t *testing.T) {
		invalidAddrInReceiversMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{
					Address: sendtx.AddrToMetaDataAddr(cardanoBridgingFeeAddr),
					Amount:  defaultMinFeeForBridging * 2,
					TokenID: primeCurrencyID,
				},
				{
					Address: sendtx.AddrToMetaDataAddr(validTestAddress),
					Amount:  utxoMinValue,
					TokenID: primeCurrencyID,
				},
			},
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, invalidAddrInReceiversMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: utxoMinValue*2 + 1},
			{Address: appConfig.CardanoChains[srcChain].TreasuryAddress, Amount: minOperationFee},
		}

		tx := indexer.Tx{
			Metadata: invalidAddrInReceiversMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "multisig amount is not equal to sum of receiver amounts+fee")
	})

	t.Run("ValidateAndAddClaim fee in receivers less than minimum", func(t *testing.T) {
		feeInReceiversLessThanMinMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrCardano,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions: []sendtx.BridgingRequestMetadataTransaction{
				{
					Address: sendtx.AddrToMetaDataAddr(cardanoBridgingFeeAddr),
					Amount:  defaultMinFeeForBridging - 1,
					TokenID: primeCurrencyID,
				},
			},
			OperationFee: minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, feeInReceiversLessThanMinMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: defaultMinFeeForBridging - 1},
			{Address: appConfig.CardanoChains[srcChain].TreasuryAddress, Amount: minOperationFee},
		}

		tx := indexer.Tx{
			Metadata: feeInReceiversLessThanMinMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "bridging fee in metadata receivers is less than minimum")
	})

	t.Run("ValidateAndAddClaim direction not allowed currency+native", func(t *testing.T) {
		for _, isNativeTokenOnSource := range []byte{0, 1} {
			// deep copy (clone) with json marshalling
			var newAppConfig *cCore.AppConfig

			appConfig := getAppConfig(false)

			bytes, err := json.Marshal(appConfig)
			require.NoError(t, err)

			require.NoError(t, json.Unmarshal(bytes, &newAppConfig))

			newAppConfig.CardanoChains[common.ChainIDStrPrime].DestinationChains = map[string]common.TokenPairs{
				common.ChainIDStrCardano: []common.TokenPair{
					{SourceTokenID: primeWrappedTokenID, DestinationTokenID: cardanoCurrencyID, TrackSourceToken: true, TrackDestinationToken: true},
				},
			}
			newAppConfig.CardanoChains[common.ChainIDStrCardano].DestinationChains = map[string]common.TokenPairs{
				common.ChainIDStrPrime: []common.TokenPair{
					{SourceTokenID: cardanoCurrencyID, DestinationTokenID: primeWrappedTokenID, TrackSourceToken: true, TrackDestinationToken: true},
				},
			}
			newAppConfig.CardanoChains[common.ChainIDStrCardano].ChainID = common.ChainIDStrCardano
			newAppConfig.CardanoChains[common.ChainIDStrPrime].ChainID = common.ChainIDStrPrime
			newAppConfig.BridgingAddressesManager = appConfig.BridgingAddressesManager

			tokenID := primeCurrencyID
			srcChainID, dstChainID := common.ChainIDStrPrime, common.ChainIDStrCardano
			txOutput := &indexer.TxOutput{
				Address: primeBridgingAddr,
				Amount:  1_000_000,
			}

			if isNativeTokenOnSource == 1 {
				tokenID = cardanoWrappedTokenID
				srcChainID, dstChainID = dstChainID, srcChainID
				txOutput.Address = cardanoBridgingAddr
			}

			validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
				BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
				DestinationChainID: dstChainID,
				SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
				Transactions: []sendtx.BridgingRequestMetadataTransaction{
					{
						Address: common.SplitString(validTestAddress, 40),
						Amount:  1_000_000,
						TokenID: tokenID,
					},
				},
				OperationFee: minOperationFee,
				BridgingFee:  defaultMinFeeForBridging,
			})
			require.NoError(t, err)
			require.NotNil(t, validMetadata)

			proc := NewSkylineBridgingRequestedProcessor(
				&RefundDisabledProcessorImpl{},
				hclog.NewNullLogger(),
				chainInfos,
				nil,
			)

			err = proc.ValidateAndAddClaim(&cCore.BridgeClaims{}, &core.CardanoTx{
				Tx: indexer.Tx{
					Hash:     [32]byte(common.NewHashFromHexString("0x2244FF")),
					Metadata: validMetadata,
					Outputs: []*indexer.TxOutput{
						txOutput,
						{Address: appConfig.CardanoChains[srcChainID].TreasuryAddress, Amount: minOperationFee},
					},
				},
				OriginChainID: srcChainID,
			}, newAppConfig)
			require.Error(t, err)
			require.ErrorContains(t, err, "no bridging path from source chain "+srcChainID+" to destination chain "+dstChainID)
		}
	})

	t.Run("ValidateAndAddClaim more than allowed", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: common.SplitString(cardanoBridgingFeeAddr, 40),
				Amount:  defaultMinFeeForBridging * 2,
				TokenID: primeCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				TokenID: primeCurrencyID,
				Amount:  maxAmountAllowedToBridgeDfm + 1,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  defaultMinFeeForBridging*2 + maxAmountAllowedToBridgeDfm + 1,
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		tx := indexer.Tx{
			Hash:     txHash,
			Metadata: validMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorError", claims, cardanoTx, appConfig).Return(nil)
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "sum of receiver amounts")
		require.ErrorContains(t, err, "greater than maximum allowed")
	})

	t.Run("ValidateAndAddClaim more tokens than allowed", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: common.SplitString(cardanoBridgingFeeAddr, 40),
				Amount:  minFeeForBridgingTokens * 2,
				TokenID: primeCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				TokenID: primeWrappedTokenID,
				Amount:  maxTokenAmountAllowedToBridgeDfm * 2,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  minOperationFee + minFeeForBridgingTokens*2,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     wrappedTokenPrime.Name,
						Amount:   maxTokenAmountAllowedToBridgeDfm * 2,
					},
				},
			},
			{Address: appConfig.CardanoChains[srcChain].TreasuryAddress, Amount: minOperationFee},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "greater than maximum allowed")
	})

	t.Run("ValidateAndAddClaim - native token - currency under min allowed", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				TokenID: primeWrappedTokenID,
				Amount:  utxoMinValue,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			BridgingFee:        minFeeForBridgingTokens,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  minFeeForBridgingTokens,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     wrappedTokenPrime.Name,
						Amount:   utxoMinValue,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "sum of receiver amounts+fee is under the minimum allowed")
	})

	t.Run("ValidateAndAddClaim valid", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: common.SplitString(cardanoBridgingFeeAddr, 40),
				Amount:  minFeeForBridgingTokens * 2,
				TokenID: primeCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				Amount:  utxoMinValue,
				TokenID: primeWrappedTokenID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				Amount:  maxTokenAmountAllowedToBridgeDfm,
				TokenID: usdtTokenID,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  minFeeForBridgingTokens * 2,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     wrappedTokenPrime.Name,
						Amount:   utxoMinValue,
					},
					{
						PolicyID: policyID,
						Name:     "USDT",
						Amount:   maxTokenAmountAllowedToBridgeDfm,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.NoError(t, err)
		require.True(t, claims.Count() == 1)
		require.Len(t, claims.BridgingRequestClaims, 1)
		require.Equal(t, txHash[:], claims.BridgingRequestClaims[0].ObservedTransactionHash)
		require.Equal(t, destinationChainID, appConfig.ChainIDConverter.ToChainIDStr(claims.BridgingRequestClaims[0].DestinationChainId))
		require.Len(t, claims.BridgingRequestClaims[0].Receivers, len(receivers))
		require.Equal(t, strings.Join(receivers[1].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)
		require.Equal(t, new(big.Int).SetUint64(receivers[1].Amount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[0].Amount))
		require.Equal(t, new(big.Int).SetUint64(receivers[2].Amount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[1].AmountWrapped))
		require.Equal(t, new(big.Int).SetUint64(feeAddrBridgingAmount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[2].Amount))
		require.Equal(t, strings.Join(receivers[0].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[len(receivers)-1].DestinationAddress)
	})

	t.Run("ValidateAndAddClaim valid - currency on source", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: common.SplitString(cardanoBridgingFeeAddr, 40),
				Amount:  minFeeForBridgingTokens * 2,
				TokenID: primeCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				Amount:  utxoMinValue,
				TokenID: primeCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				Amount:  utxoMinValue,
				TokenID: primeCurrencyID,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  2*utxoMinValue + minFeeForBridgingTokens*2,
				Tokens:  []indexer.TokenAmount{},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.NoError(t, err)
		require.True(t, claims.Count() == 1)
		require.Len(t, claims.BridgingRequestClaims, 1)
		require.Equal(t, txHash[:], claims.BridgingRequestClaims[0].ObservedTransactionHash)
		require.Equal(t, destinationChainID, appConfig.ChainIDConverter.ToChainIDStr(claims.BridgingRequestClaims[0].DestinationChainId))
		require.Len(t, claims.BridgingRequestClaims[0].Receivers, len(receivers))
		require.Equal(t, strings.Join(receivers[1].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)
		require.Equal(t, new(big.Int).SetUint64(receivers[1].Amount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[0].AmountWrapped))
		require.Equal(t, new(big.Int).SetUint64(receivers[2].Amount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[1].AmountWrapped))
		require.Equal(t, new(big.Int).SetUint64(feeAddrBridgingAmount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[2].Amount))
		require.Equal(t, strings.Join(receivers[0].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[len(receivers)-1].DestinationAddress)
	})

	t.Run("ValidateAndAddClaim valid - tokens on source - eth destination", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrNexus

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: []string{nexusBridgingFeeAddr},
				Amount:  minFeeForBridgingTokens * 2,
				TokenID: primeCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validNexusAddr),
				Amount:  utxoMinValue,
				TokenID: primeWrappedTokenID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validNexusAddr),
				Amount:  maxTokenAmountAllowedToBridgeDfm,
				TokenID: usdtTokenID,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  minFeeForBridgingTokens * 2,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     wrappedTokenPrime.Name,
						Amount:   utxoMinValue,
					},
					{
						PolicyID: policyID,
						Name:     "USDT",
						Amount:   maxTokenAmountAllowedToBridgeDfm,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.NoError(t, err)
		require.True(t, claims.Count() == 1)
		require.Len(t, claims.BridgingRequestClaims, 1)
		require.Equal(t, txHash[:], claims.BridgingRequestClaims[0].ObservedTransactionHash)
		require.Equal(t, destinationChainID, appConfig.ChainIDConverter.ToChainIDStr(claims.BridgingRequestClaims[0].DestinationChainId))
		require.Len(t, claims.BridgingRequestClaims[0].Receivers, len(receivers))
		require.Equal(t, strings.Join(receivers[1].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)
		require.Equal(t, new(big.Int).SetUint64(receivers[1].Amount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[0].AmountWrapped))
		require.Equal(t, new(big.Int).SetUint64(receivers[2].Amount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[1].AmountWrapped))
		require.Equal(t, feeAddrBridgingAmountEvm, claims.BridgingRequestClaims[0].Receivers[2].Amount)
		require.Equal(t, strings.Join(receivers[0].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[2].DestinationAddress)
	})

	t.Run("ValidateAndAddClaim valid - currency on source - eth destination", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrNexus

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: []string{nexusBridgingFeeAddr},
				Amount:  minFeeForBridgingTokens * 2,
				TokenID: cardanoCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validNexusAddr),
				Amount:  utxoMinValue,
				TokenID: cardanoCurrencyID,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrCardano

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: cardanoBridgingAddr,
				Amount:  utxoMinValue + minFeeForBridgingTokens*2,
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.NoError(t, err)
		require.True(t, claims.Count() == 1)
		require.Len(t, claims.BridgingRequestClaims, 1)
		require.Equal(t, txHash[:], claims.BridgingRequestClaims[0].ObservedTransactionHash)
		require.Equal(t, destinationChainID, appConfig.ChainIDConverter.ToChainIDStr(claims.BridgingRequestClaims[0].DestinationChainId))
		require.Len(t, claims.BridgingRequestClaims[0].Receivers, len(receivers))
		require.Equal(t, strings.Join(receivers[1].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)
		require.Equal(t, new(big.Int).SetUint64(receivers[1].Amount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[0].AmountWrapped))
		require.Equal(t, feeAddrBridgingAmountEvm, claims.BridgingRequestClaims[0].Receivers[1].Amount)
		require.Equal(t, strings.Join(receivers[0].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[1].DestinationAddress)
	})

	t.Run("ValidateAndAddClaim - receiver check on eth destination", func(t *testing.T) {
		// a valid cardano -> nexus request; the cardano currency is wrapped on nexus
		newTx := func(senderAddr string) *core.CardanoTx {
			metadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
				BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
				DestinationChainID: common.ChainIDStrNexus,
				SenderAddr:         sendtx.AddrToMetaDataAddr(senderAddr),
				Transactions: []sendtx.BridgingRequestMetadataTransaction{
					{
						Address: []string{nexusBridgingFeeAddr},
						Amount:  minFeeForBridgingTokens * 2,
						TokenID: cardanoCurrencyID,
					},
					{
						Address: sendtx.AddrToMetaDataAddr(validNexusAddr),
						Amount:  utxoMinValue,
						TokenID: cardanoCurrencyID,
					},
				},
				OperationFee: minOperationFee,
			})
			require.NoError(t, err)

			return &core.CardanoTx{
				Tx: indexer.Tx{
					Hash:     [32]byte(common.NewHashFromHexString("0x2244FF")),
					Metadata: metadata,
					Outputs: []*indexer.TxOutput{
						{Address: cardanoBridgingAddr, Amount: utxoMinValue + minFeeForBridgingTokens*2},
						{Address: cardanoTreasuryAddress, Amount: minOperationFee},
					},
				},
				OriginChainID: common.ChainIDStrCardano,
			}
		}

		newGateway := func(allowed bool, err error) *eth.EVMGatewaySmartContractMock {
			gateway := &eth.EVMGatewaySmartContractMock{}
			gateway.On("IsReceiverAllowed", mock.Anything, primeWrappedTokenID, goEthCommon.HexToAddress(validNexusAddr)).
				Return(allowed, err)

			return gateway
		}

		newProc := func(
			refundProcessor core.CardanoTxSuccessRefundProcessor, gateway eth.IEVMGatewaySmartContract,
		) *BridgingRequestedProcessorSkylineImpl {
			return NewSkylineBridgingRequestedProcessor(refundProcessor, hclog.NewNullLogger(), chainInfos,
				cUtils.ReceiverCheckers{common.ChainIDStrNexus: cUtils.NewReceiverChecker(common.ChainIDStrNexus, gateway, hclog.NewNullLogger())})
		}

		t.Run("allowed receiver", func(t *testing.T) {
			gateway := newGateway(true, nil)
			appConfig := getAppConfig(true)
			claims := &cCore.BridgeClaims{}

			proc := newProc(NewRefundRequestProcessorSkyline(hclog.NewNullLogger(), chainInfos), gateway)

			require.NoError(t, proc.ValidateAndAddClaim(claims, newTx(validTestAddress), appConfig))
			require.Len(t, claims.BridgingRequestClaims, 1)
			require.Empty(t, claims.RefundRequestClaims)
			gateway.AssertExpectations(t)
		})

		// the Gateway also returns false while it is paused
		t.Run("blocked receiver is refunded", func(t *testing.T) {
			gateway := newGateway(false, nil)
			appConfig := getAppConfig(true)
			claims := &cCore.BridgeClaims{}

			proc := newProc(NewRefundRequestProcessorSkyline(hclog.NewNullLogger(), chainInfos), gateway)

			require.NoError(t, proc.ValidateAndAddClaim(claims, newTx(validTestAddress), appConfig))
			require.Empty(t, claims.BridgingRequestClaims)
			require.Len(t, claims.RefundRequestClaims, 1)
			gateway.AssertExpectations(t)
		})

		t.Run("blocked receiver whose refund fails its checks", func(t *testing.T) {
			gateway := newGateway(false, nil)
			appConfig := getAppConfig(true)
			claims := &cCore.BridgeClaims{}

			proc := newProc(NewRefundRequestProcessorSkyline(hclog.NewNullLogger(), chainInfos), gateway)

			// the refund needs a valid cardano sender address
			err := proc.ValidateAndAddClaim(claims, newTx("addr1"), appConfig)
			require.ErrorContains(t, err, "refund validation failed")
			require.NotErrorIs(t, err, cCore.ErrTransientValidation)
			require.Zero(t, claims.Count())
			gateway.AssertExpectations(t)
		})

		t.Run("rpc error is transient and not refunded", func(t *testing.T) {
			gateway := newGateway(false, errors.New("connection refused"))
			appConfig := getAppConfig(true)
			claims := &cCore.BridgeClaims{}

			// no expectations: a call to the refund processor fails the test
			refundProcessor := &core.CardanoTxSuccessRefundProcessorMock{}
			refundProcessor.On("HandleBridgingProcessorPreValidate", mock.Anything, appConfig).Return(nil)

			proc := newProc(refundProcessor, gateway)

			err := proc.ValidateAndAddClaim(claims, newTx(validTestAddress), appConfig)
			require.ErrorIs(t, err, cCore.ErrTransientValidation)
			require.ErrorContains(t, err, "connection refused")
			require.Zero(t, claims.Count())
			refundProcessor.AssertNotCalled(t, "HandleBridgingProcessorError",
				mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})

		t.Run("chain without receiver check", func(t *testing.T) {
			appConfig := getAppConfig(true)
			claims := &cCore.BridgeClaims{}

			proc := NewSkylineBridgingRequestedProcessor(
				NewRefundRequestProcessorSkyline(hclog.NewNullLogger(), chainInfos), hclog.NewNullLogger(), chainInfos, nil)

			require.NoError(t, proc.ValidateAndAddClaim(claims, newTx(validTestAddress), appConfig))
			require.Len(t, claims.BridgingRequestClaims, 1)
		})

		// The bridge contract adds a bridging request's amount to the source chain only when the
		// claim's retry counter is zero, a refund claim with ShouldDecrementHotWallet and retry
		// counter zero subtracts it again, and a failed refund batch gives nothing back. Once a
		// refund was claimed, a later bridging claim would leave the source chain undercounted, so
		// the request has to stay a refund even if its receiver is allowed again.
		t.Run("request stays a refund after its refund batch failed and the receiver is allowed again", func(t *testing.T) {
			appConfig := getAppConfig(true)
			appConfig.TryCountLimits = cCore.TryCountLimits{
				MaxBatchTryCount:  70,
				MaxSubmitTryCount: 50,
				MaxRefundTryCount: 50,
			}
			tx := newTx(validTestAddress)

			// the bridging batch failed, and the receiver is now blocked
			tx.BatchTryCount = 1

			claims := &cCore.BridgeClaims{}
			proc := newProc(NewRefundRequestProcessorSkyline(hclog.NewNullLogger(), chainInfos), newGateway(false, nil))

			require.NoError(t, proc.ValidateAndAddClaim(claims, tx, appConfig))
			require.Empty(t, claims.BridgingRequestClaims)
			require.Len(t, claims.RefundRequestClaims, 1)
			// the contract subtracts the amount from the source chain for this claim
			require.True(t, claims.RefundRequestClaims[0].ShouldDecrementHotWallet)
			require.Zero(t, claims.RefundRequestClaims[0].RetryCounter)

			// the refund batch failed, and the receiver is allowed again
			tx.BatchTryCount = 2
			tx.RefundTryCount = 1

			claims = &cCore.BridgeClaims{}
			proc = newProc(NewRefundRequestProcessorSkyline(hclog.NewNullLogger(), chainInfos), newGateway(true, nil))

			require.NoError(t, proc.ValidateAndAddClaim(claims, tx, appConfig))
			require.Empty(t, claims.BridgingRequestClaims,
				"a bridging claim with a non-zero retry counter does not add the amount back to the source chain")
			require.Len(t, claims.RefundRequestClaims, 1)
			// a refund retry: the contract does not subtract the amount a second time
			require.True(t, claims.RefundRequestClaims[0].ShouldDecrementHotWallet)
			require.Equal(t, uint64(1), claims.RefundRequestClaims[0].RetryCounter)
		})

		t.Run("request is dropped, not bridged, after its refund tries are used up", func(t *testing.T) {
			appConfig := getAppConfig(true)
			appConfig.TryCountLimits = cCore.TryCountLimits{
				MaxBatchTryCount:  70,
				MaxSubmitTryCount: 50,
				MaxRefundTryCount: 50,
			}
			tx := newTx(validTestAddress)
			tx.BatchTryCount = 51
			tx.RefundTryCount = 51

			claims := &cCore.BridgeClaims{}
			proc := newProc(NewRefundRequestProcessorSkyline(hclog.NewNullLogger(), chainInfos), newGateway(true, nil))

			require.ErrorContains(t, proc.ValidateAndAddClaim(claims, tx, appConfig), "try count exceeded")
			require.Empty(t, claims.BridgingRequestClaims)
			require.Empty(t, claims.RefundRequestClaims)
		})
	})

	t.Run("ValidateAndAddClaim - native token - not first bridging address", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: common.SplitString(cardanoBridgingFeeAddr, 40),
				Amount:  minFeeForBridgingTokens * 2,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				TokenID: primeCurrencyID,
				Amount:  utxoMinValue,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr2,
				Amount:  minFeeForBridgingTokens * 2,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     wrappedTokenPrime.Name,
						Amount:   utxoMinValue,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "with some unknown tokens")
	})

	//nolint:dupl
	t.Run("ValidateAndAddClaim - native token - valid", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: common.SplitString(cardanoBridgingFeeAddr, 40),
				Amount:  minFeeForBridgingTokens * 2,
				TokenID: primeCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				TokenID: primeWrappedTokenID,
				Amount:  utxoMinValue,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  minFeeForBridgingTokens * 2,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     wrappedTokenPrime.Name,
						Amount:   utxoMinValue,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.NoError(t, err)
		require.True(t, claims.Count() == 1)
		require.Len(t, claims.BridgingRequestClaims, 1)
		require.Equal(t, txHash[:], claims.BridgingRequestClaims[0].ObservedTransactionHash)
		require.Equal(t, destinationChainID, appConfig.ChainIDConverter.ToChainIDStr(claims.BridgingRequestClaims[0].DestinationChainId))
		require.Len(t, claims.BridgingRequestClaims[0].Receivers, len(receivers))
		require.Equal(t, strings.Join(receivers[1].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)
		require.Equal(t, new(big.Int).SetUint64(receivers[1].Amount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[0].Amount))
		require.Equal(t, new(big.Int).SetUint64(feeAddrBridgingAmount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[1].Amount))
		require.Equal(t, strings.Join(receivers[0].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[1].DestinationAddress)
	})

	//nolint:dupl
	t.Run("ValidateAndAddClaim - native token - valid #2", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: common.SplitString(cardanoBridgingFeeAddr, 40),
				Amount:  minFeeForBridgingTokens * 2,
				TokenID: primeCurrencyID,
			},
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				Amount:  utxoMinValue,
				TokenID: primeWrappedTokenID,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  minFeeForBridgingTokens * 2,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     wrappedTokenPrime.Name,
						Amount:   utxoMinValue,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.NoError(t, err)
		require.True(t, claims.Count() == 1)
		require.Len(t, claims.BridgingRequestClaims, 1)
		require.Equal(t, txHash[:], claims.BridgingRequestClaims[0].ObservedTransactionHash)
		require.Equal(t, destinationChainID, appConfig.ChainIDConverter.ToChainIDStr(claims.BridgingRequestClaims[0].DestinationChainId))
		require.Len(t, claims.BridgingRequestClaims[0].Receivers, len(receivers))
		require.Equal(t, strings.Join(receivers[1].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)
		require.Equal(t, new(big.Int).SetUint64(receivers[1].Amount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[0].Amount))
		require.Equal(t, new(big.Int).SetUint64(feeAddrBridgingAmount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[1].Amount))
		require.Equal(t, strings.Join(receivers[0].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[1].DestinationAddress)
	})

	t.Run("ValidateAndAddClaim - native token - valid #3", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				Amount:  utxoMinValue,
				TokenID: primeWrappedTokenID,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			BridgingFee:        minFeeForBridgingTokens * 3,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: primeBridgingAddr,
				Amount:  minFeeForBridgingTokens * 3,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     wrappedTokenPrime.Name,
						Amount:   utxoMinValue,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		cardanoTx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     txHash,
				Metadata: validMetadata,
				Outputs:  txOutputs,
			},
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.NoError(t, err)
		require.True(t, claims.Count() == 1)
		require.Len(t, claims.BridgingRequestClaims, 1)
		require.Equal(t, txHash[:], claims.BridgingRequestClaims[0].ObservedTransactionHash)
		require.Equal(t, destinationChainID, appConfig.ChainIDConverter.ToChainIDStr(claims.BridgingRequestClaims[0].DestinationChainId))
		require.Len(t, claims.BridgingRequestClaims[0].Receivers, len(receivers)+1)

		require.Equal(t, strings.Join(receivers[0].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)
		require.Equal(t, new(big.Int).SetUint64(receivers[0].Amount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[0].Amount))
		require.Equal(t, new(big.Int).SetUint64(feeAddrBridgingAmount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[1].Amount))
		require.Equal(t, strings.Join(receivers[0].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)
	})

	t.Run("ValidateAndAddClaim - native token - invalid", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: sendtx.AddrToMetaDataAddr(validTestAddress),
				Amount:  utxoMinValue,
				TokenID: primeWrappedTokenID,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: minFeeForBridgingTokens + utxoMinValue},
			{Address: appConfig.CardanoChains[srcChain].TreasuryAddress, Amount: minOperationFee},
		}

		tx := indexer.Tx{
			Hash:     txHash,
			Metadata: validMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "bridging fee in metadata receivers is less than minimum")
	})

	t.Run("ValidateAndAddClaim - native token - invalid #2", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrCardano

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: sendtx.AddrToMetaDataAddr(validPrimeTestAddress),
				TokenID: primeWrappedTokenID,
				Amount:  utxoMinValue,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			BridgingFee:        250_000,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrPrime

		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{Address: primeBridgingAddr, Amount: minFeeForBridgingTokens + utxoMinValue},
			{Address: appConfig.CardanoChains[srcChain].TreasuryAddress, Amount: minOperationFee},
		}

		tx := indexer.Tx{
			Hash:     txHash,
			Metadata: validMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.Error(t, err)
		require.ErrorContains(t, err, "bridging fee in metadata receivers is less than minimum")
	})

	t.Run("ValidateAndAddClaim - native token - valid #4", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrPrime

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: sendtx.AddrToMetaDataAddr(validPrimeTestAddress),
				TokenID: cardanoWrappedTokenID,
				Amount:  utxoMinValue,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			BridgingFee:        minFeeForBridgingTokens * 3,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrCardano

		bridgingAddrAmountDfm := uint64(minFeeForBridgingTokens * 3)
		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: cardanoBridgingAddr,
				Amount:  bridgingAddrAmountDfm,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     wrappedTokenCardano.Name,
						Amount:   utxoMinValue,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		tx := indexer.Tx{
			Hash:     txHash,
			Metadata: validMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.NoError(t, err)
		require.True(t, claims.Count() == 1)
		require.Len(t, claims.BridgingRequestClaims, 1)
		require.Equal(t, txHash[:], claims.BridgingRequestClaims[0].ObservedTransactionHash)
		require.Equal(t, destinationChainID, appConfig.ChainIDConverter.ToChainIDStr(claims.BridgingRequestClaims[0].DestinationChainId))
		require.Len(t, claims.BridgingRequestClaims[0].Receivers, len(receivers)+1)

		require.Equal(t, strings.Join(receivers[0].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)
		require.Equal(t, new(big.Int).SetUint64(receivers[0].Amount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[0].Amount))
		require.Equal(t, new(big.Int).SetUint64(feeAddrBridgingAmount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[1].Amount))
		require.Equal(t, strings.Join(receivers[0].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)

		require.Equal(t, common.DfmToWei(big.NewInt(int64(bridgingAddrAmountDfm))), claims.BridgingRequestClaims[0].NativeCurrencyAmountSource)
		require.Equal(t, big.NewInt(0), claims.BridgingRequestClaims[0].WrappedTokenAmountSource)
		require.Equal(t, common.DfmToWei(big.NewInt(int64(feeAddrBridgingAmount))), claims.BridgingRequestClaims[0].NativeCurrencyAmountDestination)
		require.Equal(t, big.NewInt(0), claims.BridgingRequestClaims[0].WrappedTokenAmountDestination)
	})

	t.Run("ValidateAndAddClaim - native token, always track - valid #5", func(t *testing.T) {
		const destinationChainID = common.ChainIDStrPrime

		txHash := [32]byte(common.NewHashFromHexString("0x2244FF"))
		receivers := []sendtx.BridgingRequestMetadataTransaction{
			{
				Address: sendtx.AddrToMetaDataAddr(validPrimeTestAddress),
				TokenID: cardanoWrappedTokenID,
				Amount:  utxoMinValue,
			},
		}

		validMetadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: destinationChainID,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       receivers,
			BridgingFee:        minFeeForBridgingTokens * 3,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)
		require.NotNil(t, validMetadata)

		appConfig := getAppConfig(false)

		srcChain := common.ChainIDStrCardano

		bridgingAddrAmountDfm := uint64(minFeeForBridgingTokens * 3)
		claims := &cCore.BridgeClaims{}
		txOutputs := []*indexer.TxOutput{
			{
				Address: cardanoBridgingAddr,
				Amount:  bridgingAddrAmountDfm,
				Tokens: []indexer.TokenAmount{
					{
						PolicyID: policyID,
						Name:     wrappedTokenCardano.Name,
						Amount:   utxoMinValue,
					},
				},
			},
			{
				Address: appConfig.CardanoChains[srcChain].TreasuryAddress,
				Amount:  minOperationFee,
			},
		}

		tx := indexer.Tx{
			Hash:     txHash,
			Metadata: validMetadata,
			Outputs:  txOutputs,
		}

		cardanoTx := &core.CardanoTx{
			Tx:            tx,
			OriginChainID: srcChain,
		}

		appConfig.CardanoChains[common.ChainIDStrPrime].AlwaysTrackCurrencyAndWrappedCurrency = true
		appConfig.CardanoChains[common.ChainIDStrCardano].AlwaysTrackCurrencyAndWrappedCurrency = true

		refundRequestProcessorMock := &core.CardanoTxSuccessRefundProcessorMock{
			SuccessProc: &core.CardanoTxSuccessProcessorMock{},
		}
		refundRequestProcessorMock.On(
			"HandleBridgingProcessorPreValidate", cardanoTx, appConfig).Return(nil)

		proc := NewSkylineBridgingRequestedProcessor(
			refundRequestProcessorMock,
			hclog.NewNullLogger(),
			chainInfos,
			nil,
		)

		err = proc.ValidateAndAddClaim(claims, cardanoTx, appConfig)
		require.NoError(t, err)
		require.True(t, claims.Count() == 1)
		require.Len(t, claims.BridgingRequestClaims, 1)
		require.Equal(t, txHash[:], claims.BridgingRequestClaims[0].ObservedTransactionHash)
		require.Equal(t, destinationChainID, appConfig.ChainIDConverter.ToChainIDStr(claims.BridgingRequestClaims[0].DestinationChainId))
		require.Len(t, claims.BridgingRequestClaims[0].Receivers, len(receivers)+1)

		require.Equal(t, strings.Join(receivers[0].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)
		require.Equal(t, new(big.Int).SetUint64(receivers[0].Amount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[0].Amount))
		require.Equal(t, new(big.Int).SetUint64(feeAddrBridgingAmount),
			common.WeiToDfm(claims.BridgingRequestClaims[0].Receivers[1].Amount))
		require.Equal(t, strings.Join(receivers[0].Address, ""),
			claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)

		utxoMinValueWei := common.DfmToWei(big.NewInt(int64(utxoMinValue)))
		require.Equal(t, common.DfmToWei(big.NewInt(int64(bridgingAddrAmountDfm))), claims.BridgingRequestClaims[0].NativeCurrencyAmountSource)
		require.Equal(t, utxoMinValueWei, claims.BridgingRequestClaims[0].WrappedTokenAmountSource)
		require.Equal(t, new(big.Int).Add(utxoMinValueWei, common.DfmToWei(big.NewInt(int64(feeAddrBridgingAmount)))),
			claims.BridgingRequestClaims[0].NativeCurrencyAmountDestination)
		require.Equal(t, big.NewInt(0), claims.BridgingRequestClaims[0].WrappedTokenAmountDestination)
	})
}
