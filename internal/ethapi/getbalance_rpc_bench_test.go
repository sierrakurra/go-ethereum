package ethapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	defaultRPCURL     = "http://127.0.0.1:8545"
	defaultBlockTag   = "latest"
	defaultRPCTimeout = 5 * time.Second
)

type rpcRequest struct {
	JSONRPC string        `json:"jsonrpc"`
	Method  string        `json:"method"`
	Params  []interface{} `json:"params"`
	ID      uint64        `json:"id"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      uint64    `json:"id"`
	Result  string    `json:"result"`
	Error   *rpcError `json:"error"`
}

func BenchmarkEthGetBalanceRPC(b *testing.B) {
	rpcURL := envOrDefault("GETH_BENCH_RPC_URL", defaultRPCURL)
	blockTag := envOrDefault("GETH_BENCH_BLOCK_TAG", defaultBlockTag)
	timeout := loadTimeout(b)
	addresses := loadAddresses(b)

	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			MaxIdleConns:        256,
			MaxIdleConnsPerHost: 256,
			IdleConnTimeout:     90 * time.Second,
			DisableCompression:  true,
		},
	}
	defer client.CloseIdleConnections()

	payloads := buildPayloads(b, addresses, blockTag)
	var seq uint64

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx := int(atomic.AddUint64(&seq, 1)-1) % len(payloads)
		if err := callGetBalance(context.Background(), client, rpcURL, payloads[idx]); err != nil {
			b.Fatalf("eth_getBalance failed at iter=%d: %v", i, err)
		}
	}
}

func callGetBalance(ctx context.Context, client *http.Client, rpcURL string, payload []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rpcURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("do request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
		return fmt.Errorf("http status %s, body=%q", resp.Status, strings.TrimSpace(string(body)))
	}

	var decoded rpcResponse
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	if decoded.Error != nil {
		return fmt.Errorf("rpc error code=%d message=%q", decoded.Error.Code, decoded.Error.Message)
	}
	if decoded.Result == "" {
		return fmt.Errorf("empty result in rpc response")
	}
	return nil
}

func buildPayloads(b *testing.B, addresses []string, blockTag string) [][]byte {
	b.Helper()

	payloads := make([][]byte, 0, len(addresses))
	for i, addr := range addresses {
		req := rpcRequest{
			JSONRPC: "2.0",
			Method:  "eth_getBalance",
			Params:  []interface{}{addr, blockTag},
			ID:      uint64(i + 1),
		}
		raw, err := json.Marshal(req)
		if err != nil {
			b.Fatalf("marshal rpc payload for %s: %v", addr, err)
		}
		payloads = append(payloads, raw)
	}
	return payloads
}

func loadAddresses(b *testing.B) []string {
	b.Helper()

	if filePath := strings.TrimSpace(os.Getenv("GETH_BENCH_ADDRS_FILE")); filePath != "" {
		f, err := os.Open(filePath)
		if err != nil {
			b.Fatalf("open GETH_BENCH_ADDRS_FILE=%s: %v", filePath, err)
		}
		defer f.Close()

		var out []string
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			out = append(out, line)
		}
		if err := sc.Err(); err != nil {
			b.Fatalf("scan addresses file %s: %v", filePath, err)
		}
		if len(out) == 0 {
			b.Fatalf("addresses file is empty: %s", filePath)
		}
		return out
	}

	if raw := strings.TrimSpace(os.Getenv("GETH_BENCH_ADDRESSES")); raw != "" {
		fields := strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t'
		})
		var out []string
		for _, f := range fields {
			if trimmed := strings.TrimSpace(f); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		if len(out) == 0 {
			b.Fatalf("GETH_BENCH_ADDRESSES is set but no addresses parsed")
		}
		return out
	}

	if one := strings.TrimSpace(os.Getenv("GETH_BENCH_ADDRESS")); one != "" {
		return []string{one}
	}

	b.Fatalf(
		"set one of GETH_BENCH_ADDRS_FILE, GETH_BENCH_ADDRESSES or GETH_BENCH_ADDRESS for benchmark targets",
	)
	return nil
}

func loadTimeout(b *testing.B) time.Duration {
	b.Helper()

	raw := strings.TrimSpace(os.Getenv("GETH_BENCH_RPC_TIMEOUT"))
	if raw == "" {
		return defaultRPCTimeout
	}
	if asInt, err := strconv.Atoi(raw); err == nil && asInt > 0 {
		return time.Duration(asInt) * time.Second
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed <= 0 {
		b.Fatalf("invalid GETH_BENCH_RPC_TIMEOUT=%q (examples: 5s or 10)", raw)
	}
	return parsed
}

func envOrDefault(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}
