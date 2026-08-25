// Package test_reviewer contains REVIEWER-AUTHORED tests that demonstrate
// defects in the submitted implementation. None of the production code is
// modified: every test here composes the candidate's own packages.
//
// Run with:
//
//	go test ./review/test_reviewer/... -v
//	go test ./review/test_reviewer/... -race -v
package test_reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/walletservice/internal/domain"
	"github.com/walletservice/internal/handler"
	"github.com/walletservice/internal/service"
	"github.com/walletservice/internal/storage/memory"
)

// TestMain silences the service's structured logs and chi's request logger so
// the failure output below reads as a clean defect report.
func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	// chi's middleware.Logger writes to its own os.Stdout logger; swap the
	// package-level default (test-side only — no production code is touched).
	middleware.DefaultLogger = middleware.RequestLogger(
		&middleware.DefaultLogFormatter{Logger: log.New(io.Discard, "", 0), NoColor: true},
	)
	os.Exit(m.Run())
}

// ---------------------------------------------------------------------------
// Shared fixtures
// ---------------------------------------------------------------------------

type stores struct {
	wallets *memory.WalletStore
	txns    *memory.TransactionStore
	idemp   *memory.IdempotencyStore
}

func newStores() *stores {
	return &stores{
		wallets: memory.NewWalletStore(),
		txns:    memory.NewTransactionStore(),
		idemp:   memory.NewIdempotencyStore(),
	}
}

// newServer wires the candidate's real stack behind an httptest server.
func newServer(t *testing.T) (*httptest.Server, *stores) {
	t.Helper()
	s := newStores()
	svc := service.NewWalletService(s.wallets, s.txns, s.idemp)
	srv := httptest.NewServer(handler.NewRouter(handler.NewWalletHandler(svc)))
	t.Cleanup(srv.Close)
	return srv, s
}

func mustCreateWallet(t *testing.T, baseURL, name string) string {
	t.Helper()
	body := fmt.Sprintf(`{"customer_name":%q}`, name)
	resp, err := http.Post(baseURL+"/wallets", "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatalf("create wallet: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create wallet: status %d", resp.StatusCode)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode wallet: %v", err)
	}
	return out.ID
}

func postTopUp(t *testing.T, baseURL, walletID string, rupees float64) (int, []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"amount":%v}`, rupees)
	resp, err := http.Post(baseURL+"/wallets/"+walletID+"/topup", "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatalf("topup: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func postDeduct(t *testing.T, baseURL, walletID, idempKey string, rupees float64) (int, []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"amount":%v}`, rupees)
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/wallets/"+walletID+"/deduct", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", idempKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("deduct: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func getBalanceRupees(t *testing.T, baseURL, walletID string) float64 {
	t.Helper()
	resp, err := http.Get(baseURL + "/wallets/" + walletID + "/balance")
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Balance float64 `json:"balance"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode balance: %v", err)
	}
	return out.Balance
}

// ledgerNetPaise returns sum(CREDIT) - sum(DEBIT) straight from the ledger.
// For a correct wallet service this must always equal the stored balance.
func ledgerNetPaise(t *testing.T, s *stores, walletID string) int64 {
	t.Helper()
	txns, err := s.txns.GetByWalletID(context.Background(), walletID)
	if err != nil {
		t.Fatalf("ledger read: %v", err)
	}
	var net int64
	for _, tx := range txns {
		switch tx.Type {
		case domain.TransactionTypeCredit:
			net += tx.Amount
		case domain.TransactionTypeDebit:
			net -= tx.Amount
		}
	}
	return net
}

func storedBalancePaise(t *testing.T, s *stores, walletID string) int64 {
	t.Helper()
	w, err := s.wallets.GetByID(context.Background(), walletID)
	if err != nil {
		t.Fatalf("wallet read: %v", err)
	}
	return w.Balance
}

// ---------------------------------------------------------------------------
// Instrumented repository decorators (used to make races deterministic)
// ---------------------------------------------------------------------------

// barrierWalletRepo wraps a WalletRepository and blocks inside GetByID until
// `parties` callers have arrived. This turns a probabilistic interleaving into
// a deterministic one: every participant is guaranteed to read the SAME
// pre-mutation balance before any of them writes.
type barrierWalletRepo struct {
	domain.WalletRepository
	once    sync.Once
	mu      sync.Mutex
	parties int
	arrived int
	release chan struct{}
	armed   bool
}

func newBarrierWalletRepo(inner domain.WalletRepository, parties int) *barrierWalletRepo {
	return &barrierWalletRepo{
		WalletRepository: inner,
		parties:          parties,
		release:          make(chan struct{}),
		armed:            true,
	}
}

// disarm stops the barrier from blocking further calls (used for setup/asserts).
func (r *barrierWalletRepo) disarm() {
	r.mu.Lock()
	r.armed = false
	r.mu.Unlock()
	r.once.Do(func() { close(r.release) })
}

func (r *barrierWalletRepo) GetByID(ctx context.Context, id string) (*domain.Wallet, error) {
	w, err := r.WalletRepository.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	armed := r.armed
	if armed {
		r.arrived++
		last := r.arrived >= r.parties
		r.mu.Unlock()
		if last {
			r.once.Do(func() { close(r.release) })
		}
		// everyone leaves with the same snapshot (guarded against hangs)
		select {
		case <-r.release:
		case <-time.After(5 * time.Second):
		}
	} else {
		r.mu.Unlock()
	}
	return w, nil
}

// barrierIdempotencyStore blocks inside Get until `parties` callers arrive, so
// concurrent retries of the SAME idempotency key are guaranteed to both observe
// "key not present".
type barrierIdempotencyStore struct {
	domain.IdempotencyStore
	once    sync.Once
	mu      sync.Mutex
	parties int
	arrived int
	release chan struct{}
	armed   bool
}

func newBarrierIdempotencyStore(inner domain.IdempotencyStore, parties int) *barrierIdempotencyStore {
	return &barrierIdempotencyStore{
		IdempotencyStore: inner,
		parties:          parties,
		release:          make(chan struct{}),
		armed:            true,
	}
}

func (s *barrierIdempotencyStore) disarm() {
	s.mu.Lock()
	s.armed = false
	s.mu.Unlock()
	s.once.Do(func() { close(s.release) })
}

func (s *barrierIdempotencyStore) Get(ctx context.Context, key string) (*domain.IdempotencyRecord, bool, error) {
	rec, found, err := s.IdempotencyStore.Get(ctx, key)

	s.mu.Lock()
	armed := s.armed
	if armed {
		s.arrived++
		last := s.arrived >= s.parties
		s.mu.Unlock()
		if last {
			s.once.Do(func() { close(s.release) })
		}
		select {
		case <-s.release:
		case <-time.After(5 * time.Second):
		}
	} else {
		s.mu.Unlock()
	}
	return rec, found, err
}

// failingSetIdempotencyStore simulates a degraded idempotency backend (e.g.
// Redis reachable for reads, rejecting writes) — Get works, Set always fails.
type failingSetIdempotencyStore struct {
	domain.IdempotencyStore
	setErr error
}

func (s *failingSetIdempotencyStore) Set(_ context.Context, _ string, _ *domain.IdempotencyRecord) error {
	return s.setErr
}

// panicOnceTxnRepo simulates a process crash / unrecoverable fault occurring
// AFTER the balance UPDATE but BEFORE the ledger INSERT is durable.
type panicOnceTxnRepo struct {
	domain.TransactionRepository
	mu       sync.Mutex
	panicked bool
	enabled  bool
}

func (r *panicOnceTxnRepo) Create(ctx context.Context, txn *domain.Transaction) error {
	r.mu.Lock()
	fire := r.enabled && !r.panicked
	if fire {
		r.panicked = true
	}
	r.mu.Unlock()

	if fire {
		panic("simulated crash between balance UPDATE and ledger INSERT")
	}
	return r.TransactionRepository.Create(ctx, txn)
}
