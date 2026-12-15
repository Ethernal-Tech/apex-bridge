# Apex Bridge componentes written in Go

# How to go get private repo
```shell
$ git config url."git@github.com:Ethernal-Tech/solana-infrastructure.git".insteadOf "https://github.com/Ethernal-Tech/solana-infrastructure"
$ GOPRIVATE=github.com/Ethernal-Tech/solana-infrastructure go get github.com/Ethernal-Tech/solana-infrastructure@dev
```

# How to generate go binding for smart contract(s)
- Let's say we will place smart contract repositories in the directory `/home/igor/development/ethernal/apex-bridge/`
- Clone them:
```shell
   git clone https://github.com/Ethernal-Tech/apex-bridge-smartcontracts/   
```
```shell
   git clone https://github.com/Ethernal-Tech/apex-evm-gateway
```
- Build them:
```shell
cd apex-bridge-smartcontracts && npm i && npx hardhat compile && cd ..
```
```shell
cd apex-evm-gateway && npm i && npx hardhat compile && cd ..
```
- Generate bridge bindings with the command:
```shell
BASEPATH=/home/igor/development/ethernal/apex-bridge/apex-bridge-smartcontracts/
solc --base-path "${BASEPATH}" --include-path "${BASEPATH}node_modules" \
       --abi ${BASEPATH}contracts/Bridge.sol -o ./contractbinding/contractbuild \
       --optimize --via-ir --overwrite
abigen --abi ./contractbinding/contractbuild/Bridge.abi --pkg main \
       --type BridgeContract --out ./contractbinding/BridgeContract.go --pkg contractbinding
```
- Generate nexus bindings with the command:
```shell
BASEPATH=/home/igor/development/ethernal/apex-bridge/apex-evm-gateway/
solcjs --base-path "${BASEPATH}" --include-path "${BASEPATH}node_modules" -p \
       --abi ${BASEPATH}contracts/Gateway.sol -o ./contractbinding/contractbuild --optimize
abigen --abi ./contractbinding/contractbuild/contracts_Gateway_sol_Gateway.abi --pkg main \
       --type Gateway --out ./contractbinding/GatewayContract.go --pkg contractbinding
```

# Solana binaries
Required solana binaries could be installed using: https://solana.com/docs/intro/installation

# How to generate blade secrets
```shell
$ blade secrets init --insecure --data-dir ./blade-secrets
```

# How to generate cardano keys for cardano batcher(s)
```shell
$ go run ./main.go wallet-create --chain prime --validator-data-dir /home/bbs/cardano --show-pk
```
- instead of using `--validator-data-dir`, it is possible to set the blade configuration file with `--validator-config /path_to_config/config.json`
- It's possible to use the `--type stake` flag if we want a wallet that includes the stake signing key as well

# How to generate bls keys for cardano relayer(s)
```shell
$ go run ./main.go wallet-create --chain prime --validator-data-dir /home/bbs/cardano --type relayer-cardano --show-pk
```
- instead of using `--validator-data-dir`, it is possible to set the blade configuration file with 
`--validator-config path_to_config/config.json`

# How to generate bls keys for evm batcher(s)
```shell
$ go run ./main.go wallet-create --chain nexus --validator-data-dir /home/bbs/cardano --type evm --show-pk
```
- instead of using `--validator-data-dir`, it is possible to set the blade configuration file with 
`--validator-config path_to_config/config.json`

# How to generate key for solana batcher(s)
```shell
$ go run ./main.go wallet-create --chain solana --validator-data-dir /home/bbs/cardano --type batcher-solana --show-pk
```

- instead of using `--validator-data-dir`, it is possible to set the blade configuration file with 
`--validator-config path_to_config/config.json`


# Bitcoin: wallets, registration and config

Bitcoin keys are BIP340 (x-only) keys; private keys are never printed, so `--show-pk` is refused. `batcher-bitcoin`
creates the multisig (payment) and the fee key, `relayer-bitcoin` creates the relayer boost key and prints the P2TR
address to fund (it never holds bridge funds). The network comes from `--btc-network` or from `--chain-ids-config`
(`bitcoinNetwork` of the chain):

```shell
$ go run ./main.go wallet-create --chain bitcoin --validator-data-dir /home/bbs/cardano --type batcher-bitcoin
$ go run ./main.go wallet-create --chain bitcoin --validator-data-dir /home/bbs/cardano --type relayer-bitcoin --btc-network regtest
```

**Replacing keys (`--force`).** Rotate the old key out of the validator set on Blade first: replacing the key alone
breaks batch signing for the chain. `--force` is refused unless `--confirm-rotate <old x-only public key>` matches the
stored key (for `batcher-bitcoin` the multisig key; confirming it replaces BOTH batcher keys, multisig and fee). The old
secret is copied to `<name>_rotated_<unix time>` before it is replaced, and the replaced public keys are printed. To
undo a rotation, copy `<name>_rotated_<unix time>` back to `<name>` in the secrets backend before re-registering. A `relayer-bitcoin` key may hold boost funds: move them before
rotating.

```shell
$ go run ./main.go wallet-create --chain bitcoin --validator-data-dir /home/bbs/cardano --type batcher-bitcoin \
    --force --confirm-rotate <old multisig x-only key>
```

Register the chain with `register-chain --chain bitcoin --type 3` (the payment key goes to key[0], the fee key to
key[1], each with a BIP340 proof of possession), and generate its config with `generate-configs bitcoin-chain`
(`--btc-node-url`, `--btc-network`, `--btc-max-fee-rate` and `--btc-max-boost-fee-sats` are required;
`--chain-ids-config` adds the chain entry with its `bitcoinNetwork`; changing the network of an existing entry needs
`--btc-allow-network-change`).

**Fee rate settings (mainnet).** `--btc-max-fee-rate` is the spending cap of the bridge. The accepted ceiling of
10,000,000 sat/kvB is not a recommendation: set it far below it (a few times the usual rate), because the multiplied rate
(x1.20 batch, x1.75 cancel) is paid from the fee pool. Use a fee window (`feeRate.window`) of at least 3 so one block
cannot move the rate. Keep `minFeeForBridging` equal in the oracle and batcher configs (they share one `BitcoinChainConfig`).

**Fee address runbook.** Never move the UTXOs of the fee address by hand. Every batch spends the fee change of the
transaction that settled the previous one, so a transaction that spends a fee UTXO and is not the batch, its cancel or
another version of it raises `CRITICAL ALERT: the fee input of the previous Bitcoin batch was spent by a transaction
that is neither ...` and stops the batcher: a foreign spender broke the chain. Find that transaction first. The check is deliberately strict (a HARD STOP): the
spender must be the batch, its cancel, or a version tagged with the batch id that pays the same receivers as the record
Blade confirmed. A version with another receiver set, or a consolidation version of a payout batch, raises the same
CRITICAL ALERT: Blade's accounting of what was paid diverged from the chain and an operator must investigate (the
oracle side belongs to the batch-failure task, AD-1276). To add fee
funds, send new UTXOs to the fee address (a larger top-up joins the batch when the fee change cannot pay alone).
`ALERT: the bridging address cannot pay the batch without a dust remainder` is a stuck state: it clears with a new
deposit (preferred). A manual top-up of the bridging address clears it too, but the bridge does not track it in
`ChainTokens`, so it breaks the accounting of the bridging address; wait for a deposit when you can.

**Coinbase outputs.** A miner may pay a coinbase output to the bridging or the fee address. The batcher does not
spend it until it is mature: a coinbase output of height h is offered only when h <= H - 99 (H is the reference height
of the batch), because a spend under 100 confirmations is rejected by the node and would stall the batch. Batch 1 never
takes a coinbase output as its required fee input, even a mature one (it would change the required input when the coin
matures and the versions of batch 1 would no longer conflict); with only coinbase fee coins the fee address counts as
empty, so send it a regular UTXO. A mature coinbase coin at the fee address can still join a batch as an extra fee
input, but it is never batch 1's required input.

**Node credentials.** Use the node's cookie file: `--btc-node-auth cookie:/path/to/.cookie`. `user:password` given on the
command line ends up in shell history; pass it as `--btc-node-auth env:VARIABLE` or with `--btc-node-auth-file <path>`
instead. Whatever the source, a `user:password` is written in plain text into the generated configs, so
`generate-configs bitcoin-chain` writes the validator components and relayer configs with mode 0600 when they hold a
`user:password` (new files are 0600 too; an existing file keeps its mode otherwise). Each file is replaced atomically,
but the validator components config, the relayer config and the chain ids file are not written as one transaction: if
the command fails in between, the files written so far stay updated, so rerun it.

**Bitcoin relayer broadcasting.** The relayer sends a confirmed batch with `sendrawtransaction` through `nodeRpc`, and
tries the optional `fallbackBroadcasters` (same format as `nodeRpc`) when the node does not take it. A fallback's
acceptance counts only when the primary node itself knows the transaction, checked with `getmempoolentry` and then
`getrawtransaction`. Run the primary node with `-txindex=1`: without it a fallback-accepted transaction that is already
mined cannot be verified, and the batch is retried until the node's mempool or index shows it.

# How to generate ecdsa keys for evm relayer(s)
```shell
$ go run ./main.go wallet-create --chain nexus --validator-data-dir /home/bbs/cardano --type relayer-evm --show-pk
```
- instead of using `--validator-data-dir`, it is possible to set the blade configuration file with 
`--validator-config path_to_config/config.json`

# How to generate key for cardano relayer
```shell
$ go run ./main.go wallet-create --chain prime --validator-data-dir /home/bbs/cardano --type relayer-cardano --network-id 1
```

# How to generate key for solana relayer
```shell
$ go run ./main.go wallet-create --chain prime --validator-data-dir /home/bbs/cardano --type relayer-solana --network-id 2
```

# How to store an existing solana key instead of generating one
Works for `--type relayer-solana`, `batcher-solana`, `solana_admin`, `new_solana_admin` and `solana_program`, with either the local
secrets manager (`--validator-data-dir`) or a secrets manager config such as AWS SSM (`--validator-config`).
```shell
$ go run ./main.go wallet-create --chain solana --validator-config /path/aws_config.json --type batcher-solana \
        --key-file /path/existing-keypair.json
```
- `--key-file` takes a solana-keygen JSON keypair file; `--key KEY` (base58, base64 or keypair JSON) also works but leaves
  the key in shell history
- storing the key that is already there is a no-op; if a different key is already stored the command fails unless
  `--force` is set, which replaces it

# How to generate key for blade admin
```shell
$ go run ./main.go wallet-create blade --type admin --key KEY --config CONFIG_PATTH
```

# How to generate key for blade proxy admin
```shell
$ go run ./main.go wallet-create blade --type proxy --key KEY --config CONFIG_PATTH
```

# How to register chain for validator
```shell
$ go run ./main.go register-chain \
        --chain-ids-config ./chainIDsConfig.json \
        --chain prime \
        --type 0 \
        --validator-data-dir /home/bbs/blade \
        --token-supply 20000000 \
        --wrapped-token-supply 0 \
        --bridge-url https://polygon-mumbai.blockpi.network/v1/rpc/public \
        --bridge-addr 0x8F371EeFe210ad18a2Ce45d51B48E56aBa1a58A9        
```
- instead of `--validator-data-dir` it is possible to set blade configuration file with `--validator-config /path/config.json`.

# How to create multisig address
```shell
$ go run ./main.go create-addresses \
        --chain-ids-config ./chainIDsConfig.json \
        --network-id network_ID \
        --testnet-magic 3311 \
        --bridge-url http://127.0.0.1:12013 \
        --bridge-addr 0xABEF000000000000000000000000000000000000 \
        --bridge-key BRIDGE_ADMIN_PRIVATE_KEY \
        --generate-custodial-address \
        --chain prime
```
- optional `--show-policy-script` flag
- optional `--cardano-cli-binary-name`
- instead of `--bridge-key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

# How to generate config files
All options
``` shell
$ go run ./main.go generate-configs \
        --validator-data-dir <path to bridge chain data directory when using local secrets manager> \
        --validator-config <path to bridge chain secrets manager config file> \
        --output-dir <path to config jsons output directory> \
        --output-validator-components-file-name <validator components config json output file name>.json \
        --output-relayer-file-name <relayer config json output file name>.json \
        --bridge-node-url <node URL of bridge chain> \
        --bridge-sc-address <bridging smart contract address on bridge chain> \
        --dbs-path <path to where databases will be stored> \
        --logs-path <path to where logs will be stored> \
        --api-port <port at which API should run> \
        --api-keys <api key 1> \
        --api-keys <api key 2> 
```
optionally, the --telemetry <prometheusip:port,datadogip:port> flag can be used if telemetry is desired

Minimal example
``` shell
$ go run ./main.go generate-configs \
        --validator-data-dir ./blade-dir \
        --bridge-node-url https://bridge.com \
        --bridge-sc-address 0x816402271eE6D9078Fc8Cb537aDBDD58219485BB \
        --api-keys test_api_key_1
```

Skyline minimal example
``` shell
$ apex-bridge generate-configs skyline \
        --validator-data-dir ./blade-dir \
        --bridge-node-url https://bridge.com \
        --bridge-sc-address 0x816402271eE6D9078Fc8Cb537aDBDD58219485BB \
        --api-keys test_api_key_1
```

Cardano chain all options
``` shell
$ apex-bridge generate-configs cardano-chain \
        --network-address <address of the chain network> \
        --network-magic <network magic of the chain network> \
        --network-id <network id of the chain network> \
        --ogmios-url <ogmios URL for the chain network> \
        --blockfrost-url <blockfrost URL for the chain network> \
        --blockfrost-api-key <blockfrost API key> \
        --socket-path <socket path for the chain network> \
        --ttl-slot-inc <ttl slot increment> \
        --slot-rounding-threshold <slot rounding threshold> \
        --starting-block <slot:hash> \
        --utxo-min-amount <minimal UTXO value for the chain> \
        --min-fee-for-bridging <minimal bridging fee> \
        --block-confirmation-count <block confirmation count> \
        --treasury-address <treasury address for the chain> \
        --min-operation-fee <minimal operation fee> \
        --chain-id <chain id> \
        --native-token-destination-chain-id <wrapped token destination chain id> \
        --native-token-name <wrapped token full name> \
        --allowed-directions <allowed bridging directions> \
        --output-validator-components-file-name <validator components config json output file name> \
        --output-relayer-file-name <relayer config json output file name> \
        --empty-blocks-threshold <maximum number of empty blocks for blocks submitter to skip> \
        --dbs-path <path to where databases will be stored> \
        --min-fee-for-bridging-tokens <minimal bridging fee for bridging tokens for the chain> \
        --minting-script-tx-input-hash <tx input hash used for referencing minting script> \
	--minting-script-tx-input-index <tx input index used for referencing minting script> \
	--nft-policy-id <the policy ID of the NFT used in the minting script> \
	--nft-name <the name of the NFT used in the minting script> \
	--relayer-address <relayer address for paying collaterals on the chain> \
        --cardano-cli-binary-name <name of the cardano-cli binary for this chain> \
        --output-dir <path to config jsons output directory> 
```

Add cardano chain config minimal example
``` shell
$ apex-bridge generate-configs cardano-chain \
        --network-address localhost:13001 \
        --network-magic 142 \
        --network-id 3 \
        --ogmios-url https://prime.ogmios.com \
        --ttl-slot-inc 6 \
        --min-fee-for-bridging 10000000 \
        --treasury-address "addr_test1v25acu09yv4z2jc026ss5hhgfu5nunfp9z7gkamae43t6fc8gx3pf" \
        --min-operation-fee 1999999 \
        --block-confirmation-count 10 \
        --chain-id "prime" \
        --native-token-destination-chain-id "cardano" \
        --native-token-name "29f8873beb52e126f207a2dfd50f7cff556806b5b4cba9834a7b26a8.4b6173685f546f6b656e" \
        --allowed-directions "cardano" \
        --output-validator-components-file-name "vc_config.json"
```

Evm chain config all options
``` shell
$ apex-bridge generate-configs evm-chain \
        --evm-node-url <node URL> \
        --evm-chain-id <numeric EVM chain id (eth_chainId), required> \
        --evm-ttl-block-inc <ttl block increment> \
        --evm-block-rounding-threshold <block rounding threshold> \
        --evm-no-batch-period-percent <part of the rounding window at both ends in which no batch is created, 0 - default 0.2> \
        --evm-starting-block <block number> \
        --evm-num-block-confirmations <num> \
        --evm-confirmation-strategy <finalized (default)|latest> \
        --evm-restart-tracker-pull-check <seconds without a new confirmed block before the indexer is restarted - default 150> \
        --evm-poll-interval <how often a tracker polls the rpc for new blocks - uint64 in milliseconds> \
        --evm-sync-batch-size <batch size of blocks for tracker to fetch at a time> \
        --evm-min-fee-for-bridging <minimal bridging fee> \
        --min-operation-fee <minimal operation fee> \
        --evm-relayer-gas-fee-multiplier <gas fee multiplier for evm relayer> \
        --chain-id <evm chain id> \
        --allowed-directions <allowed bridging directions> \
        --allowed-directions <allowed bridging directions> \
        --output-validator-components-file-name <validator components config json output file name> \
        --output-relayer-file-name <relayer config json output file name> \
        --empty-blocks-threshold <maximum number of empty blocks for blocks submitter to skip> \
        --dbs-path <path to where databases will be stored> \
        --relayer-config <path to relayer secrets manager config file> \
        --relayer-data-dir <path to relayer secret directory when using local secrets manager> \
        --output-dir <path to config jsons output directory> 
```

Add evm chain config minimal example
``` shell
$ apex-bridge generate-configs evm-chain \
        --evm-node-url localhost:5500 \
        --evm-chain-id 9070 \
        --evm-ttl-block-inc 10 \
        --evm-block-rounding-threshold 5 \
        --evm-starting-block 3 \
        --evm-min-fee-for-bridging 10000000 \
        --min-operation-fee 0 \
        --evm-relayer-gas-fee-multiplier 4 \
        --chain-id "nexus" \
        --allowed-directions "prime" \
        --allowed-directions "vector" \
        --output-validator-components-file-name "vc_config.json"
```

Solana chain config all options
``` shell
$ apex-bridge generate-configs solana-chain \
        --chain-id <solana chain id> \
        --sol-node-url <solana RPC URL (http or https)> \
        --sol-tracked-program <bridge program id to track> \
        --sol-block-fetch-delay <delay in ms between block fetches> \
        --sol-min-fee-for-bridging <minimal bridging fee (lamports)> \
        --sol-min-operation-fee <minimal operation fee> \
        --slot-rounding-threshold <slot rounding threshold> \
        --sol-tracker-start-block <block to start solana chain tracker from. format slot:blockNumber> \
        --treasury-address <solana treasury public key> \
        --empty-blocks-threshold <maximum number of empty blocks for blocks submitter to skip> \
        --sol-ttl-number-inc <TTL increment for solana chain> \
        --sol-confirmation-timeout <confirmation timeout for solana chain txs in milliseconds> \
        --output-validator-components-file-name <validator components config json output file name> \
        --output-relayer-file-name <relayer config json output file name> \
        --dbs-path <path to where databases will be stored> \
        --relayer-config <path to relayer secrets manager config file> \
        --relayer-data-dir <path to relayer secret directory when using local secrets manager> \
        --output-dir <path to config jsons output directory>
```

Add solana chain config minimal example
``` shell
$ apex-bridge generate-configs solana-chain \
        --chain-id "solana" \
        --sol-node-url https://api.devnet.solana.com \
        --sol-tracked-program F3rcR9BR4hnyHyPWKh3PotJrtLa7AiAo4YVtki9LC2xC \
        --treasury-address Ggc6De36VRJrgDQG8KFkGPTDbQBKQ1PSpyP9JLappixz \
        --output-validator-components-file-name "vc_config.json"
```
The keys and program id above are valid-format placeholders from tests; substitute your deployment values. Use `--relayer-data-dir` or `--relayer-config` when the generated relayer config must reference your secrets layout (same semantics as EVM). `--sol-node-url` must be a valid `http` or `https` URL. Bridging fee amount in the generated config comes from `--sol-min-fee-for-bridging` (default `1000010` lamports).

# Example of sending a transaction from the prime to the vector
```shell
$ apex-bridge sendtx \
        --chain-ids-config ./chainIDsConfig.json \
        --tx-type cardano \
        --key PRIME_WALLET_PRIVATE_KEY \
        --testnet-src 3311 \
        --addr-multisig-src addr_test1wrz24vv4tvfqsywkxn36rv5zagys2d7euafcgt50gmpgqpq4ju9uv \
        --ogmios-src http://ogmios.prime.testnet.apexfusion.org:1337 \
        --ogmios-dst http://ogmios.vector.testnet.apexfusion.org:1337 \
        --chain-src prime \
        --chain-dst vector \
        --receiver addr_test1v25acu09yv4z2jc026ss5hhgfu5nunfp9z7gkamae43t6fc8gx3pf:1_000_000 \
        --fee 1_100_000
```
- there is an optional `--stake-key` flag

# Example of sending a transaction from the vector to the prime
```shell
$ apex-bridge sendtx \
        --chain-ids-config ./chainIDsConfig.json \
        --tx-type cardano \
        --key VECTOR_WALLET_PRIVATE_KEY \
        --testnet-src 1127 \
        --addr-multisig-src addr_test1w2h482rf4gf44ek0rekamxksulazkr64yf2fhmm7f5gxjpsdm4zsg \
        --ogmios-src http://ogmios.vector.testnet.apexfusion.org:1337 \
        --ogmios-dst http://ogmios.prime.testnet.apexfusion.org:1337 \
        --chain-src vector \
        --chain-dst prime \
        --receiver addr_test1vrlt3wnp3hxermfyhfp2x9lu5u32275lf0yh3nvxkpjv7qgxl9f8y:1_234_567 \
        --fee 1_100_000 \
        --network-id-src 2
```
- there is an optional `--stake-key` flag
- optional `--cardano-cli-binary-name`

# Example of sending a transaction from the prime to the nexus
```shell
$ apex-bridge sendtx \
        --chain-ids-config ./chainIDsConfig.json \
        --tx-type cardano \
        --key PRIME_WALLET_PRIVATE_KEY \
        --ogmios-src http://ogmios.prime.testnet.apexfusion.org:1337 \
        --addr-multisig-src addr_test1wrz24vv4tvfqsywkxn36rv5zagys2d7euafcgt50gmpgqpq4ju9uv \
        --testnet-src 3311 \
        --chain-src prime \
        --chain-dst nexus \
        --receiver 0x4BC4892F8B01B9aFc99BCB827c39646EE78bCF06:1_000_000 \
        --fee 1_100_000 \
        --rpc-url https://testnet.af.route3.dev/json-rpc/p2-c
```
- there is an optional `--stake-key` flag
- optional `--cardano-cli-binary-name`

# Example of sending a transaction from the nexus to the prime
```shell
$ apex-bridge sendtx \
        --chain-ids-config ./chainIDsConfig.json \
        --tx-type evm \
        --key NEXUS_WALLET_PRIVATE_KEY \
        --rpc-url https://testnet.af.route3.dev/json-rpc/p2-c \
        --gateway-addr GATEWAY_PROXY_ADDRESS \
        --chain-src nexus \
        --fee 1000010000000000000 \
        --chain-dst prime \
        --receiver addr_test1vrlt3wnp3hxermfyhfp2x9lu5u32275lf0yh3nvxkpjv7qgxl9f8y:1000000000000000000 \
        --ogmios-dst http://ogmios.prime.testnet.apexfusion.org:1337
```
- there is an optional `--stake-key` flag
- optional `--cardano-cli-binary-name`

# Example of sending a skyline transaction from the cardano to the prime
```shell
$ apex-bridge sendtx skyline cardano \
        --chain-ids-config ./chainIDsConfig.json \
        --key CARDANO_WALLET_PRIVATE_KEY \
        --ogmios-src http://ogmios.cardano.testnet.apexfusion.org:1337 \
        --addr-multisig-src addr_test1wrz24vv4tvfqsywkxn36rv5zagys2d7euafcgt50gmpgqpq4ju9uv \
        --addr-treasury-src addr_test1wffkxzsjpdnkn4vzk7v8wgygcqvztn8ndmte8294rp2l2uqgnp993 \
        --testnet-src 1097911063 \
        --network-id-src 0 \
        --chain-src cardano \
        --src-token-id 1 \
        --fee 1_100_000 \
        --operation-fee 1_100_000 \
        --ogmios-dst http://ogmios.prime.testnet.apexfusion.org:1337 \
        --chain-dst prime \
        --receiver addr_test1vrlt3wnp3hxermfyhfp2x9lu5u32275lf0yh3nvxkpjv7qgxl9f8y:1_234_567 \
        --dst-token-name 72f3d1e6c885e4d0bdcf5250513778dbaa851c0b4bfe3ed4e1bcceb0.4b6173685f546f6b656e
```
- optional `--src-token-name` which can be used instead of `--dst-token-name`
- there is an optional `--stake-key` flag
- optional `--cardano-cli-binary-name`

# Example of sending a skyline transaction from the cardano to the nexus
```shell
$ apex-bridge sendtx skyline cardano \
        --chain-ids-config ./chainIDsConfig.json \
        --key CARDANO_WALLET_PRIVATE_KEY \
        --ogmios-src http://ogmios.cardano.testnet.apexfusion.org:1337 \
        --addr-multisig-src addr_test1wrz24vv4tvfqsywkxn36rv5zagys2d7euafcgt50gmpgqpq4ju9uv \
        --addr-treasury-src addr_test1wffkxzsjpdnkn4vzk7v8wgygcqvztn8ndmte8294rp2l2uqgnp993 \
        --testnet-src 1097911063 \
        --network-id-src 0 \
        --chain-src cardano \
        --src-token-id 1 \
        --src-token-name 72f3d1e6c885e4d0bdcf5250513778dbaa851c0b4bfe3ed4e1bcceb0.4b6173685f546f6b656e \
        --fee 1_100_000 \
        --operation-fee 1_100_000 \
        --chain-dst nexus \
        --rpc-url https://testnet.af.route3.dev/json-rpc/p2-c \
        --receiver 0x1111:1_234_567 \
        --dst-token-contract-addr 0x22222
```
- there is an optional `--stake-key` flag
- optional `--cardano-cli-binary-name`
- optional `--dst-token-contract-addr` is used when destination is an EVM chain and the destination token is ERC-20.

# Example of sending a skyline transaction from the nexus to the cardano
```shell
$ apex-bridge sendtx skyline evm \
        --chain-ids-config ./chainIDsConfig.json \
        --key EVM_WALLET_PRIVATE_KEY \
        --rpc-url https://testnet.af.route3.dev/json-rpc/p2-c \
        --gateway-addr 0x3333 \
        --native-token-wallet-contract-addr 0x4444 \
        --chain-src nexus \
        --src-token-id 1 \
        --src-token-contract-addr 0x22222 \
        --fee 1_100_000 \
        --chain-dst cardano \
        --ogmios-dst http://ogmios.cardano.testnet.apexfusion.org:1337 \
        --receiver addr_test1wrz24vv4tvfqsywkxn36rv5zagys2d7euafcgt50gmpgqpq4ju9uv:1_234_567 \
        --dst-token-name 72f3d1e6c885e4d0bdcf5250513778dbaa851c0b4bfe3ed4e1bcceb0.4b6173685f546f6b656e
```
- `--src-token-name` flag should be set to `lovelace` only when sending the native currency and omitted in all other cases.
- there is an optional `--stake-key` flag
- optional `--cardano-cli-binary-name`
- optional `--src-token-contract-addr` is used when source token is ERC-20 on an EVM source chain.

# Example of sending a skyline transaction from the solana to the nexus
```shell
$ apex-bridge sendtx skyline solana \
        --chain-ids-config ./chainIDsConfig.json \
        --key SOLANA_WALLET_PRIVATE_KEY \
        --solana-url http://localhost:8899 \
        --program-id CkTNcuk9EELmuR65eCfzKfz8XpDvJ27FPFHauGHVD1E9 \
        --addr-treasury-src AXXWYCH6PNm6AGjaasPG1maarfQvRedSw18wj91Nem1F \
        --chain-src solana \
        --src-token-id 31 \
        --fee 6_000_010 \
        --operation-fee 1_500_000 \
        --chain-dst nexus \
        --rpc-url https://testnet.af.route3.dev/json-rpc/p2-c \
        --receiver 0x1111:1_234_567 \
        --dst-token-contract-addr 0x86Fb92b4d5888e56BD54900e43f139e1993F73Ce
```
- optional `--dst-token-contract-addr` is used when destination is an EVM chain and the destination token is ERC-20.
- optional `--dst-token-name` is used when destination is an Cardano chain.

# How to Deploy Nexus Smart Contracts
Default example (bls keys are retrieved from bridge and gateway address is updated on the bridge):
```shell
$ apex-bridge deploy-evm \
        --chain-ids-config ./chainIDsConfig.json \
        --url http://127.0.0.1:12001 \
        --key NEXUS_OR_EVM_PRIVATE_KEY \
        --dir /tmp \
        --clone \
        --min-fee 100\
        --min-bridging-amount 200\
        --min-token-bridging-amount 300\
        --min-operation-fee 400\
        --currency-token-id 1\
        --bridge-url http://127.0.0.1:12013 \
        --bridge-addr 0xABEF000000000000000000000000000000000000 \
        --bridge-key BRIDGE_ADMIN_WALLET_PRIVATE_KEY \
```
- all amounts should be entered in wei decimals
- `--currency-token-id` flag is the ecosystem token id of the currency of the chain the SCs are being deployed to
- instead of `--key` and `--bridge-key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.
- `--key` for bridge SC is the key of `ProxyContractsAdmin`, and for nexus is the key of owner/initial deployer
- `BRIDGE_ADMIN_WALLET_PRIVATE_KEY` is the wallet used with `--blade-admin` when starting blade
- optional `gas-limit` flag if 5_242_880 of gas is not enough for transaction

Example with explicit bls keys:
```shell
$ apex-bridge deploy-evm \
        --chain-ids-config ./chainIDsConfig.json \
        --url http://127.0.0.1:12001 \
        --key 1841ffaeb5015fa5547e42a2524214e9b55deda3cc26676ff9823bca98b25c94 \
        --dir /tmp \
        --bls-key 0x.... \
        --bls-key 0x.... \
        --bls-key 0x.... \
        --bls-key 0x.... \        
```
- optional `--min-fee`, min-fee value can be specified for the Gateway contract
- optional `--clone` which should be used with `--repo REPOSITORY_URL` and `--branch BRANCH_NAME` flags
- optional `--min-bridging-amount` - for the Gateway contract, new min-bridging-amount can be defined
- optional `gas-limit` flag if 5_242_880 of gas is not enough for transaction
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

# How to upgrade bridge/gateway contracts
```shell
$ apex-bridge deploy-evm upgrade \
        --url http://127.0.0.1:12001 \
        --key NEXUS_OR_EVM_PRIVATE_KEY \
        --dir /tmp \
        --branch main \
        --repo https://github.com/Ethernal-Tech/apex-bridge-smartcontracts \
        --contract Admin:0xABEF000000000000000000000000000000000006
```
- optional `--dynamic-tx`
- optional `--gas-limit` flag if 5_242_880 of gas is not enough for transaction
- optional `--clone` which should be used with `--repo REPOSITORY_URL` and `--branch BRANCH_NAME` flags
- optional `--contract` can contain additional function call `--contract Admin:0xABEF000000000000000000000000000000000006:functionName:fnArg1;fnArg2`
- `--key` for bridge SC is the key of `ProxyContractsAdmin`, and for nexus is the key of owner/initial deployer
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

# How to deploy bridge/gateway contracts
```shell
$ apex-bridge deploy-evm deploy-contract \
        --contract-dir /home/apex-bridge-smartcontracts \
        --contract-name BridgeAddresses \
        --dependencies 0xaBef000000000000000000000000000000000000 \
        --key NEXUS_OR_EVM_PRIVATE_KEY \
        --owner 0xb1995c4276F222cF11Ce78338A0F588579367286 \
        --upgrade-admin 0x7Af59817518702AB59936916c55bB552555BDEa5 \
        --url http://127.0.0.1:12001
```

- optional `--dynamic-tx`
- optional `--clone` which should be used with `--repo REPOSITORY_URL` and `--branch BRANCH_NAME` flags
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

# How to Set validators data on Nexus Smart Contracts
Default example (bls keys are retrieved from bridge):
```shell
$ apex-bridge deploy-evm set-validators-chain-data \
        --chain-ids-config ./chainIDsConfig.json \
        --url http://127.0.0.1:12001 \
        --key NEXUS_OR_EVM_PRIVATE_KEY \
        --dir /tmp \
        --clone \
        --bridge-url http://127.0.0.1:12013 \
        --bridge-addr 0xABEF000000000000000000000000000000000000 \
        --validators-proxy-addr 0x157E8D7DA7A2282aDe8678390A4ad6ba83B0FD9E \
```
- `--key` for bridge SC is the key of `ProxyContractsAdmin`, and for nexus is the key of owner/initial deployer
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

Example with explicit bls keys:
```shell
$ apex-bridge deploy-evm set-validators-chain-data \
        --chain-ids-config ./chainIDsConfig.json \
        --url http://127.0.0.1:12001 \
        --key 1841ffaeb5015fa5547e42a2524214e9b55deda3cc26676ff9823bca98b25c94 \
        --dir /tmp \
        --clone \
        --bls-key 0x.... \
        --bls-key 0x.... \
        --bls-key 0x.... \
        --bls-key 0x.... \
        --validators-proxy-addr 0x157E8D7DA7A2282aDe8678390A4ad6ba83B0FD9E \
```
- `--key` for bridge SC is the key of `ProxyContractsAdmin`, and for nexus is the key of owner/initial deployer
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

# Bridge admin commands
```shell
$ apex-bridge bridge-admin get-chain-token-quantity \
        --chain-ids-config ./chainIDsConfig.json \
        --bridge-url http://localhost:12013 \
        --chain prime --chain nexus --chain vector
```

```shell
$ apex-bridge bridge-admin update-chain-token-quantity \
        --chain-ids-config ./chainIDsConfig.json \
        --bridge-url http://localhost:12013 \
        --chain nexus --amount 300 \
        --key 922769e22b70614d4172fc899126785841f4de7d7c009fc338923ce50683023d
```
- optional `--is-wrapped-token` bool flag
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

```shell
$ apex-bridge bridge-admin update-chain-max-number-of-transactions \
        --chain-ids-config ./chainIDsConfig.json \
        --bridge-url http://localhost:12013 \
        --chain nexus \
        --max-number-of-transactions 10 \
        --key 922769e22b70614d4172fc899126785841f4de7d7c009fc338923ce50683023d
```
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.
- Bitcoin chain: the receivers of one batch must fit a single TRUC transaction. Keep
  `max-number-of-transactions × MaxReceiversPerBridgingRequest × 43 vB` (a P2TR/P2WSH output) within
  the batcher's receiver output budget (`txbuilder.ReceiverOutputBudget`), with room for at least 2
  extra inputs:

  | Validators | Budget (1 bridging + 1 fee input) | Each extra input | Budget with 2 extra inputs |
  |---:|---:|---:|---:|
  | 4 | 9,600 vB | 133.5 vB | 9,333 vB |
  | 5 | 9,550 vB | 158.25 vB | 9,233 vB |
  | 7 | 9,483 vB | 191.75 vB | 9,099 vB |
  | 10 | 9,366 vB | 250.5 vB | 8,865 vB |

  Example: 20 × 4 × 43 = 3,440 vB fits every row. Recheck the rule whenever one of its terms grows:
  an admin raises the chain's batch size with this command, a validator config raises
  `MaxReceiversPerBridgingRequest`, or the validator set grows (larger inputs, smaller budget).
- If a Bitcoin batch does not fit, the batcher builds nothing and logs `ALERT: the receivers do not
  fit one Bitcoin batch` (`ErrTooManyOutputs`). The batcher does not split or skip transactions, so
  every following round fails the same way and no Bitcoin payout goes out. The way out is to lower
  the chain's batch size with this command: the bridge counts the transactions of the next batch
  with the current value, so the next round gets fewer transactions and builds; the rest go into
  the following batches.

```shell
$ apex-bridge bridge-admin set-min-amounts \
        --url http://127.0.0.1:12001 \
        --key 922769e22b70614d4172fc899126785841f4de7d7c009fc338923ce50683023d \
        --contract-addr 0xeefcd00000000000000000000000000000000013 \
        --min-fee 200 \
        --min-bridging-amount 100 \
        --min-token-bridging-amount 200 \
        --min-operation-fee 100 
```
- all amounts should be entered in wei decimals
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

```shell
$ apex-bridge bridge-admin treasury-addr set \
        --url http://127.0.0.1:12001 \
        --key 922769e22b70614d4172fc899126785841f4de7d7c009fc338923ce50683023d \
        --gateway-addr 0xeefcd00000000000000000000000000000000013 \
        --treasury-addr 0x2ac7dEB534901E63FBd5CEC49929B8830F3FaFF4
```
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

```shell
$ apex-bridge bridge-admin treasury-addr get \
        --url http://127.0.0.1:12001 \
        --gateway-addr 0xeefcd00000000000000000000000000000000013
```
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

```shell
$ apex-bridge bridge-admin defund \
        --chain-ids-config ./chainIDsConfig.json \
        --bridge-url http://localhost:12013 \
        --chain nexus \
        --key 922769e22b70614d4172fc899126785841f4de7d7c009fc338923ce50683023d \
        --amount 100 \
        --native-token-amount 200 \
        --addr 0xeefcd00000000000000000000000000000000000
```
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.
- there is an optional `--native-token-amount` flag, which refers to wrapped currency when `--token-id` flag is not passed
- there is an optional `--token-id` flag used for colored coins in combination with `--native-token-amount` flag

```shell
$ apex-bridge bridge-admin set-additional-data \
        --chain-ids-config ./chainIDsConfig.json \
        --bridge-url http://localhost:12013 \
        --bridge-key 922769e22b70614d4172fc899126785841f4de7d7c009fc338923ce50683023d \
        --chain nexus \
        --bridging-addr 0xeefcd00000000000000000000000000000000022 \
        --fee-addr 0xeefcd00000000000000000000000000000000021
```
- instead of `--bridge-key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

To register stake address and delegate it to the stake pool use: 
```shell
$ apex-bridge bridge-admin delegate-address-to-stake-pool \
        --chain-ids-config ./chainIDsConfig.json \
        --bridge-address-index 0 \
        --bridge-url http://localhost:12001 \
        --chain prime \
        --key 922769e22b70614d4172fc899126785841f4de7d7c009fc338923ce50683023d \
        --stake-pool pool1hvsmu7l9c23ltrncj6lkgmr6ncth7s8tx67zyj2fxl8054xyjz6 \
        --do-registration
```
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

For redelegation of stake address to another stake pool use: 
```shell
$ apex-bridge bridge-admin delegate-address-to-stake-pool \
        --chain-ids-config ./chainIDsConfig.json \
        --bridge-address-index 0 \
        --bridge-url http://localhost:12001 \
        --chain prime \
        --key 922769e22b70614d4172fc899126785841f4de7d7c009fc338923ce50683023d \
        --stake-pool pool1hvsmu7l9c23ltrncj6lkgmr6ncth7s8tx67zyj2fxl8054xyjz6
```
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

For deregistration of stake address use:
```shell
$ apex-bridge bridge-admin deregister-stake-address \
        --chain-ids-config ./chainIDsConfig.json \
        --bridge-address-index 0 \
        --bridge-url http://localhost:12001 \
        --chain prime \
        --key 922769e22b70614d4172fc899126785841f4de7d7c009fc338923ce50683023d 
```
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

```shell
$ apex-bridge bridge-admin update-bridging-addrs-count \
        --chain-ids-config ./chainIDsConfig.json \
        --bridge-url http://localhost:12001 \
        --bridging-addresses-count 5 \
        --chain prime \
        --key 922769e22b70614d4172fc899126785841f4de7d7c009fc338923ce50683023d
```
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

```shell
$ apex-bridge bridge-admin get-validators-data \
        --bridge-url http://localhost:12013 \
        --bridge-addr 0xeefcd00000000000000000000000000000000022 \
        --chain-ids-config ./chainIDsConfig.json \
        --config ./config.json
```
- optional `--cardano-cli-binary-name`

```shell
$ apex-bridge bridge-admin mint-native-token \
        --key PRIME_WALLET_PRIVATE_KEY \
        --ogmios http://ogmios.prime.testnet.apexfusion.org:1337 \
        --network-id 1 \
        --testnet-magic 3311 \
        --token-name testt \
        --amount 10
```
- optional `--stake-key` and `--show-policy-script` flags
- optional `--validity-slot NUMBER` or `--validity-slot-inc NUMBER` flag. Second one uses ogmios `getTipData`.slot + inc
- optional `--cardano-cli-binary-name`

```shell
$ apex-bridge bridge-admin deploy-cardano-script \
        --key PRIME_WALLET_PRIVATE_KEY \
        --ogmios http://ogmios.prime.testnet.apexfusion.org:1337 \
        --network-id 1 \
        --testnet-magic 3311 \
        --nft-policy-id 14b249936a64cbc96bde5a46e04174e7fb58b565103d0c3a32f8d61f \
        --nft-name-hex 54657374546F6B656E
```
- optional `--plutus-script-dir`
- optional `--cardano-cli-binary-name`

```shell
$ apex-bridge bridge-admin get-bridging-addresses-balances \
        --config ./config.json \
        --chain-ids-config ./chainIDsConfig.json \
        --indexer-dbs-path /e2e-bridge-data-tmp-Test_OnlyRunApexBridge_WithNexusAndVector/validator_1/bridging-dbs/validatorcomponents \
        --prime-wallet-addr addr_test1wrapsqy073nhdx7tz4j54q4aanhzqqgfpydftysvqyqw50cgz9hpl \
        --vector-wallet-addr addr_test1wffkxzsjpdnkn4vzk7v8wgygcqvztn8ndmte8294rp2l2uqgnp993 \
        --nexus-wallet-addr 0x2ac7dEB534901E63FBd5CEC49929B8830F3FaFF4
```

```shell
$ apex-bridge bridge-admin get-bridging-addresses-balances skyline \
        --config ./config.json \
        --chain-ids-config ./chainIDsConfig.json \
        --indexer-dbs-path /e2e-bridge-data-tmp-Test_OnlyRunSkylineBridge/validator_1/bridging-dbs/validatorcomponents \
        --prime-wallet-addr addr_test1wpg8ayttfkr2gvj47p2qkekhrx7w0ecjfdedh6ewrzjhnyg0t7rzg \
        --cardano-wallet-addr addr_test1wrzslpc4stfp78r774k96gxgv4nl2nluc84nv8xkdm0pv7cp4j05f
```

```shell
$ apex-bridge bridge-admin delegate-address-to-stake-pool \
        --chain-ids-config ./chainIDsConfig.json \
        --bridge-address-index 0 \
        --bridge-url http://localhost:12001 \
        --chain prime \
        --key 922769e22b70614d4172fc899126785841f4de7d7c009fc338923ce50683023d \
        --stake-pool pool1hvsmu7l9c23ltrncj6lkgmr6ncth7s8tx67zyj2fxl8054xyjz6
```
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

```shell
$ apex-bridge bridge-admin register-gateway-token \
        --node-url http://localhost:12001 \
        --chain-ids-config ./chainIDsConfig.json \
        --chain nexus \
        --gateway-addr 0xeefcd00000000000000000000000000000000013 \
        --gas-limit 10_000_000 \
        --token-sc-addr 0x2ac7dEB534901E63FBd5CEC49929B8830F3FaFF4 \
        --token-id 2 \
        --token-name USDT \
        --token-symbol USDT \
        --key 922769e22b70614d4172fc899126785841f4de7d7c009fc338923ce50683023d
```
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.
- `--token-sc-addr` is the address of the token contract on the chain set by `--chain`

```shell
$ apex-bridge bridge-admin redistribute-bridging-addresses-tokens \
        --chain-ids-config ./chainIDsConfig.json \
        --bridge-url http://localhost:12001 \
        --chain prime \
        --key 922769e22b70614d4172fc899126785841f4de7d7c009fc338923ce50683023d
```
- instead of `--key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

# How to get bridge and gateway smart contract version
```shell
apex-bridge sc-version \
        --node-url http://127.0.0.1:12013 \
        --addr 0xaBef000000000000000000000000000000000000:Bridge \
        --addr 0xaBef000000000000000000000000000000000001:ClaimsHelper \
        --addr 0xaBef000000000000000000000000000000000002:Claims \
        --addr 0xaBef000000000000000000000000000000000003:SignedBatches \
        --addr 0xaBef000000000000000000000000000000000004:Slots \
        --addr 0xaBef000000000000000000000000000000000005:Validators \
        --addr 0xaBef000000000000000000000000000000000006:Admin \
```
## Solana commands

# How to deploy and initialize a Solana Skyline program

Runs `solana program deploy` for the binary, then submits the on-chain initialize transaction. Validator public keys are fetched automatically from the bridge smart contract for the Solana chain (`--bridge-url`, `--bridge-addr`, `--chain-ids-config`). `--program-id` is optional; when omitted, it is derived from the program keypair file (`--key`).

```shell
apex-bridge deploy-solana deploy-program \
        --url http://127.0.0.1:8899 \
        --fee-payer ./fee-payer-key.json \
        --key ./solana-program-key.json \
        --build-path ./solana-program.so \
        --commitment confirmed \
        --admin-key ./admin-keypair.json \
        --bridge-url http://127.0.0.1:8545 \
        --bridge-addr 0x... \
        --chain-ids-config ./chain-ids.json \
        --last-id 0 \
        --min-operation-fee 1000010 \
        --min-fee-for-bridging 1000010 \
        --min-amount-to-bridge 1000000 \
        --treasury-address 8fRCHd6Kq4jQ4mLQ5VZQYhK3MnU9V3J8NTQq2q84h2jq \
        --confirmation-timeout-seconds 120
```
- instead of `--key` and `--admin-key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

# How to upgrade an existing Solana program

Runs `solana program deploy` for the binary, then submits `update_program_version` so `ProgramConfig` matches the deployment. The new semver (`--upgrade-program-version`) must not be ordered before the version already stored on-chain. `--admin-key` must be the bridge authority stored in program config.

```shell
apex-bridge deploy-solana upgrade-program \
        --url http://127.0.0.1:8899 \
        --fee-payer ./fee-payer-key.json \
        --program-id <> \
        --build-path ./solana-program.so \
        --upgrade-program-version 1.2.3 \
        --admin-key ./admin-keypair.json \
        --upgrade-authority-key ./upgrade-authority-keypair.json \
        --confirmation-timeout-seconds 120 \
        --commitment confirmed
```

- instead of `--admin-key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.
- `--upgrade-authority-key` is the keypair that is the program's BPF upgrade authority (it signs `solana program deploy`). It is optional and defaults to the admin key; set it once the upgrade authority has been moved with `set-upgrade-authority`.
- the on-chain checks (admin key equals the program config authority, version not smaller than the current one) run before the binary is deployed.
- the former `--key` flag was removed: it signed nothing.

# How to change the Solana program upgrade authority

Both the current and incoming authorities sign the transfer of the right to deploy new program binaries. With AWS SSM, use the same config for both keys. The current authority must be stored as `other_solana_admin`.

To generate and store the incoming key as `other_new_solana_admin`, run the following on the trusted runner. To import an existing keypair instead, add `--key-file /path/to/keypair.json`.

```shell
apex-bridge wallet-create --chain solana --type new_solana_admin --validator-config ./aws-ssm.json
```

To transfer program upgrade authority using those two keys, run

```shell
apex-bridge deploy-solana set-upgrade-authority \
        --url "$SOLANA_RPC_URL" \
        --program-id "$PROGRAM_ID" \
        --key-config ./aws-ssm.json
```

The runner signs in memory, and the current authority pays the fee by default. To keep private keys from deployers, give the trusted runner the SSM read and decrypt permissions and let deployers trigger only the fixed job. Anyone who can assume the runner role or change its code can read the keys.

To use existing keypair files, run

```shell
apex-bridge deploy-solana set-upgrade-authority \
        --url http://127.0.0.1:8899 \
        --program-id <> \
        --upgrade-authority-key ./current-upgrade-authority.json \
        --new-upgrade-authority-key ./new-upgrade-authority.json \
        --fee-payer ./fee-payer-key.json \
        --commitment confirmed
```

- `--new-upgrade-authority-key` can also override the incoming SSM key with a keypair file.
- `--fee-payer` is optional and defaults to the current upgrade authority key; the fee is paid by this key.
- afterwards `upgrade-program` needs `--upgrade-authority-key` pointing to the new key.

# How to change the Solana bridge admin

`set-authority` updates the admin on both the fee config and the program config in one transaction. The current admin pays the fee, and both admins sign.

```shell
apex-bridge deploy-solana set-authority \
    --url http://127.0.0.1:8899 \
    --program-id <skyline-program-id> \
    --admin-key ./current-admin.json \
    --new-authority <new-admin-public-key> \
    --new-authority-key ./new-admin.json
```

With both keys in AWS SSM, use the same config for the current signer (`other_solana_admin`) and incoming signer (`other_new_solana_admin`).

```shell
apex-bridge deploy-solana set-authority \
    --url "$SOLANA_RPC_URL" --program-id "$PROGRAM_ID" \
    --key-config "$AWS_CONFIG" --new-authority "$NEW_ADMIN_PUBLIC_KEY"
```

The incoming signer must match `--new-authority`. You can override the incoming SSM key with `--new-authority-key`. After finalization, the command reads the program config to confirm the new admin.

# Show solana program version

```shell
apex-bridge deploy-solana program-version \
        --url http://127.0.0.1:8899 \
        --program-id <skyline-program-id>
```

# How to update Solana bridge fee configuration

The transaction always submits min operation fee and bridging fee (use existing on-chain values when you only change treasury). Optionally set `--update-treasury` with `--new-treasury-address`.

```shell
apex-bridge deploy-solana update-fee-config \
        --url http://127.0.0.1:8899 \
        --program-id <> \
        --admin-key ./admin-keypair.json \
        --min-operation-fee 1000010 \
        --min-fee-for-bridging 1000010 \
        --confirmation-timeout-seconds 120
```

- instead of `--admin-key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

```shell
apex-bridge deploy-solana update-fee-config \
        --url http://127.0.0.1:8899 \
        --program-id <> \
        --admin-key ./admin-keypair.json \
        --min-operation-fee 1000010 \
        --min-fee-for-bridging 1000010 \
        --update-treasury \
        --new-treasury-address <NEW_TREASURY> \
        --confirmation-timeout-seconds 120
```

- instead of `--admin-key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

# How to register lock/unlock Solana token
```shell
apex-bridge deploy-solana register-lock-unlock-token \
        --url http://127.0.0.1:8899 \
        --admin-key ./admin-keypair.json \
        --program-id <> \
        --treasury-address <TREASURY_ADDRESS> \
        --token-id 1 \
        --token-mint <EXISTING_TOKEN_MINT> \
        --min-bridging-amount 1000000 \
        --confirmation-timeout-seconds 120
```

- instead of `--admin-key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

# How to register mint/burn Solana token
```shell
apex-bridge deploy-solana register-mint-burn-token \
        --url http://127.0.0.1:8899 \
        --program-id <> \
        --admin-key ./admin-keypair.json \
        --treasury-address <TREASURY_ADDRESS> \
        --token-id 2 \
        --token-name TOKEN2 \
        --token-symbol TOKEN2 \
        --token-uri "" \
        --token-decimals 9 \
        --min-bridging-amount 1000000 \
        --confirmation-timeout-seconds 120
```

- instead of `--admin-key` it is possible to set key secret manager configuration file with `--key-config /path/config.json`.

# How to rename a Solana mint/burn token

Use the registered token ID and a Skyline deployment that supports `rename_mint_burn_token`.
The bridge admin signs and pays the transaction fee. The command looks up the mint and
updates its on-chain name (up to 32 bytes) and symbol (up to 10 bytes).

```shell
apex-bridge deploy-solana rename-mint-burn-token \
    --url "$SOLANA_RPC_URL" --program-id "$PROGRAM_ID" \
    --token-id 2 --token-name "New Token Name" --token-symbol NEW \
    --admin-key ./admin-keypair.json
```

For an admin key in AWS SSM, replace `--admin-key ./admin-keypair.json` with
`--key-config ./aws-ssm.json`. The command reads `other_solana_admin` from the configured parameter path.

# How to submit Solana hot wallet increment tx
```shell
apex-bridge deploy-solana hot-wallet-increment \
        --url http://127.0.0.1:8899 \
        --key ./keypair.json \
        --program-id <SKYLINE_PROGRAM_ADDRESS> \
        --mint <TOKEN_MINT_ADDRESS> \
        --amount 1000000 \
        --confirmation-timeout-seconds 120
```
