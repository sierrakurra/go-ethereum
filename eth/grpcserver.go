// Copyright 2024 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package eth

import (
	"context"
	"fmt"
	"net"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/ttlcache"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/stateservice"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/rpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// stateServiceServer implements the gRPC StateService backed by the node's state
// reader. Read queries route through the shared, cache-aware reader so that hot
// accounts and slots are served from the cross-block cache instead of the trie.
type stateServiceServer struct {
	stateservice.UnimplementedStateServiceServer
	eth *Ethereum
}

// blockRefToNumberOrHash converts a protobuf BlockRef into an rpc selector,
// defaulting to the latest block when the reference is nil or explicitly latest.
func blockRefToNumberOrHash(ref *stateservice.BlockRef) (rpc.BlockNumberOrHash, error) {
	if ref == nil || ref.Latest {
		return rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber), nil
	}
	if len(ref.Hash) > 0 {
		if len(ref.Hash) != common.HashLength {
			return rpc.BlockNumberOrHash{}, status.Errorf(codes.InvalidArgument, "block hash must be %d bytes", common.HashLength)
		}
		return rpc.BlockNumberOrHashWithHash(common.BytesToHash(ref.Hash), false), nil
	}
	if ref.Number < 0 {
		return rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber), nil
	}
	return rpc.BlockNumberOrHashWithNumber(rpc.BlockNumber(ref.Number)), nil
}

// reader resolves a cache-aware state reader for the given block reference.
func (s *stateServiceServer) reader(ctx context.Context, ref *stateservice.BlockRef) (stateReader, error) {
	bnh, err := blockRefToNumberOrHash(ref)
	if err != nil {
		return stateReader{}, err
	}
	r, _, err := s.eth.APIBackend.StateReaderAndHeaderByNumberOrHash(ctx, bnh)
	if err != nil {
		return stateReader{}, status.Error(codes.NotFound, err.Error())
	}
	return stateReader{r: r}, nil
}

// stateReader is a thin wrapper that adapts read errors into gRPC status codes.
type stateReader struct {
	r interface {
		Account(addr common.Address) (*types.StateAccount, error)
		Storage(addr common.Address, slot common.Hash) (common.Hash, error)
		Code(addr common.Address, codeHash common.Hash) ([]byte, error)
	}
}

func validAddress(b []byte) (common.Address, error) {
	if len(b) != common.AddressLength {
		return common.Address{}, status.Errorf(codes.InvalidArgument, "address must be %d bytes", common.AddressLength)
	}
	return common.BytesToAddress(b), nil
}

func (s *stateServiceServer) GetAccount(ctx context.Context, req *stateservice.AccountRequest) (*stateservice.AccountResponse, error) {
	addr, err := validAddress(req.Address)
	if err != nil {
		return nil, err
	}
	rd, err := s.reader(ctx, req.Block)
	if err != nil {
		return nil, err
	}
	acct, err := rd.r.Account(addr)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if acct == nil {
		return &stateservice.AccountResponse{Exists: false}, nil
	}
	return &stateservice.AccountResponse{
		Exists:      true,
		Nonce:       acct.Nonce,
		Balance:     acct.Balance.Bytes(),
		CodeHash:    acct.CodeHash,
		StorageRoot: acct.Root.Bytes(),
	}, nil
}

func (s *stateServiceServer) GetBalance(ctx context.Context, req *stateservice.AccountRequest) (*stateservice.BalanceResponse, error) {
	addr, err := validAddress(req.Address)
	if err != nil {
		return nil, err
	}
	rd, err := s.reader(ctx, req.Block)
	if err != nil {
		return nil, err
	}
	acct, err := rd.r.Account(addr)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if acct == nil {
		return &stateservice.BalanceResponse{Balance: []byte{}}, nil
	}
	return &stateservice.BalanceResponse{Balance: acct.Balance.Bytes()}, nil
}

func (s *stateServiceServer) GetCode(ctx context.Context, req *stateservice.AccountRequest) (*stateservice.CodeResponse, error) {
	addr, err := validAddress(req.Address)
	if err != nil {
		return nil, err
	}
	rd, err := s.reader(ctx, req.Block)
	if err != nil {
		return nil, err
	}
	acct, err := rd.r.Account(addr)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if acct == nil || common.BytesToHash(acct.CodeHash) == types.EmptyCodeHash {
		return &stateservice.CodeResponse{Code: []byte{}}, nil
	}
	code, err := rd.r.Code(addr, common.BytesToHash(acct.CodeHash))
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &stateservice.CodeResponse{Code: code}, nil
}

func (s *stateServiceServer) GetStorageAt(ctx context.Context, req *stateservice.StorageRequest) (*stateservice.StorageResponse, error) {
	addr, err := validAddress(req.Address)
	if err != nil {
		return nil, err
	}
	if len(req.Slot) != common.HashLength {
		return nil, status.Errorf(codes.InvalidArgument, "slot must be %d bytes", common.HashLength)
	}
	rd, err := s.reader(ctx, req.Block)
	if err != nil {
		return nil, err
	}
	value, err := rd.r.Storage(addr, common.BytesToHash(req.Slot))
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &stateservice.StorageResponse{Value: value.Bytes()}, nil
}

func tierToProto(s ttlcache.Stats) *stateservice.CacheTierStats {
	var hitRate float64
	if total := s.Hits + s.Misses; total > 0 {
		hitRate = float64(s.Hits) / float64(total)
	}
	return &stateservice.CacheTierStats{
		Items:       int64(s.Items),
		Capacity:    int64(s.Capacity),
		Hits:        s.Hits,
		Misses:      s.Misses,
		HitRate:     hitRate,
		Evictions:   s.Evictions,
		Expirations: s.Expirations,
	}
}

func (s *stateServiceServer) GetCacheStats(ctx context.Context, _ *stateservice.CacheStatsRequest) (*stateservice.CacheStatsResponse, error) {
	cache := s.eth.blockchain.CrossBlockCache()
	if cache == nil {
		return &stateservice.CacheStatsResponse{Enabled: false}, nil
	}
	stats := cache.Stats()
	return &stateservice.CacheStatsResponse{
		Enabled:  true,
		HeadRoot: stats.HeadRoot.Bytes(),
		Accounts: tierToProto(stats.Accounts),
		Codes:    tierToProto(stats.Codes),
		Slots:    tierToProto(stats.Slots),
	}, nil
}

// startStateGRPC binds the gRPC StateService to the configured address and serves
// it on a background goroutine. It is a no-op when the endpoint is not enabled.
func (s *Ethereum) startStateGRPC() error {
	if !s.config.GRPCEnable {
		return nil
	}
	addr := fmt.Sprintf("%s:%d", s.config.GRPCHost, s.config.GRPCPort)
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("grpc listen %s: %w", addr, err)
	}
	srv := grpc.NewServer()
	stateservice.RegisterStateServiceServer(srv, &stateServiceServer{eth: s})

	s.grpcServer = srv
	go func() {
		log.Info("Started gRPC StateService", "addr", addr)
		if err := srv.Serve(lis); err != nil {
			log.Error("gRPC StateService stopped", "err", err)
		}
	}()
	return nil
}

// stopStateGRPC gracefully stops the gRPC server if it is running.
func (s *Ethereum) stopStateGRPC() {
	if s.grpcServer != nil {
		s.grpcServer.GracefulStop()
		s.grpcServer = nil
	}
}
