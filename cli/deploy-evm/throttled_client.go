package clideployevm

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

const rpcRequestDelay = 10 * time.Second

// throttledTransport sends one request at a time and waits the given delay
// after the previous request has finished before sending the next one
type throttledTransport struct {
	base     http.RoundTripper
	delay    time.Duration
	mutex    sync.Mutex
	lastDone time.Time
}

func (t *throttledTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	if !t.lastDone.IsZero() {
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(time.Until(t.lastDone.Add(t.delay))):
		}
	}

	defer func() { t.lastDone = time.Now().UTC() }()

	return t.base.RoundTrip(req)
}

func newThrottledEthClient(ctx context.Context, nodeURL string, delay time.Duration) (*ethclient.Client, error) {
	httpClient := &http.Client{
		Transport: &throttledTransport{
			base:  http.DefaultTransport,
			delay: delay,
		},
	}

	rpcClient, err := rpc.DialOptions(ctx, nodeURL, rpc.WithHTTPClient(httpClient))
	if err != nil {
		return nil, fmt.Errorf("error while dialing node %s: %w", nodeURL, err)
	}

	return ethclient.NewClient(rpcClient), nil
}
