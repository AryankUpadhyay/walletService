package test_reviewer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"unsafe"

	"github.com/walletservice/internal/domain"
	"github.com/walletservice/internal/service"
	"github.com/walletservice/internal/storage/memory"
)

// ===========================================================================
// BREAK-01 — Wallet goes NEGATIVE via int64 overflow. Single-threaded.
//
// The balance constraint is enforced only by the comparison
// `wallet.Balance < amountPaise` in Deduct. Nothing bounds TopUp:
//
//	internal/service/wallet_service.go:131  newBalance := wallet.Balance + amountPaise
//
// There is no maximum-amount validation and no overflow check, so a sequence
// of large-but-individually-valid top-ups wraps int64 and lands the wallet on
// a large NEGATIVE balance. README: "Balance (int64, paise — never negative)".
// ===========================================================================
func TestBreak01_TopUpOverflow_MakesBalanceNegative(t *testing.T) {
	srv, s := newServer(t)
	walletID := mustCreateWallet(t, srv.URL, "OverflowUser")

	// ₹9e14 == 9e16 paise. Accepted by validateRupeeAmount (positive, exactly
	// 0 decimal places) and by TopUp (amountPaise > 0).
	const rupees = 900000000000000.0
	const iterations = 120 // 120 * 9e16 = 1.08e19 > math.MaxInt64 (9.22e18)

	for i := 0; i < iterations; i++ {
		status, body := postTopUp(t, srv.URL, walletID, rupees)
		if status != http.StatusOK {
			t.Fatalf("top-up %d rejected: status=%d body=%s", i, status, body)
		}
	}

	balance := storedBalancePaise(t, s, walletID)
	t.Logf("stored balance after %d top-ups of %.0f paise: %d paise", iterations, rupees*100, balance)

	if balance >= 0 {
		t.Fatalf("expected overflow to produce a negative balance, got %d", balance)
	}
	t.Errorf("BREAK-01 CONFIRMED: wallet balance is NEGATIVE (%d paise) after only successful top-ups; "+
		"the 'never negative' invariant is not enforced anywhere in the data model", balance)

	// The API happily serves the negative balance to callers.
	if apiBalance := getBalanceRupees(t, srv.URL, walletID); apiBalance >= 0 {
		t.Errorf("expected GET /balance to expose the negative balance, got %v", apiBalance)
	} else {
		t.Logf("GET /wallets/:id/balance returns %v — a negative balance is served to clients", apiBalance)
	}
}

// ===========================================================================
// BREAK-02 — Lost update across two service instances: two ₹100 orders are
// confirmed against a wallet that only ever held ₹100.
//
// Mutual exclusion lives in the process, not in the data:
//
//	internal/service/wallet_service.go:49  walletMu sync.Map
//
// and the write is a blind absolute overwrite with no version / CAS:
//
//	internal/domain/repository.go:17  UpdateBalance(ctx, id, newBalance) error
//
// Two API pods sharing one datastore therefore interleave freely. The barrier
// below makes that interleaving deterministic rather than probabilistic.
// ===========================================================================
func TestBreak02_TwoInstances_LostUpdate_DoubleSpend(t *testing.T) {
	s := newStores()
	barrier := newBarrierWalletRepo(s.wallets, 2)

	// Two independent service instances == two API pods on one shared store.
	podA := service.NewWalletService(barrier, s.txns, s.idemp)
	podB := service.NewWalletService(barrier, s.txns, s.idemp)

	ctx := context.Background()
	wallet, err := podA.CreateWallet(ctx, "TwoPodUser")
	if err != nil {
		t.Fatalf("create wallet: %v", err)
	}
	barrier.disarm() // don't block setup
	if _, err := podA.TopUp(ctx, wallet.ID, 10000); err != nil {
		t.Fatalf("topup: %v", err)
	}

	// Re-arm for the racing deductions.
	barrier = newBarrierWalletRepo(s.wallets, 2)
	podA = service.NewWalletService(barrier, s.txns, s.idemp)
	podB = service.NewWalletService(barrier, s.txns, s.idemp)

	var wg sync.WaitGroup
	results := make([]error, 2)
	for i, pod := range []service.WalletService{podA, podB} {
		wg.Add(1)
		go func(i int, pod service.WalletService) {
			defer wg.Done()
			_, _, err := pod.Deduct(ctx, wallet.ID, 10000, fmt.Sprintf("order-%d", i))
			results[i] = err
		}(i, pod)
	}
	wg.Wait()
	barrier.disarm()

	succeeded := 0
	for _, err := range results {
		if err == nil {
			succeeded++
		}
	}
	balance := storedBalancePaise(t, s, wallet.ID)
	ledger := ledgerNetPaise(t, s, wallet.ID)
	t.Logf("successful deductions=%d  stored balance=%d paise  ledger net=%d paise", succeeded, balance, ledger)

	if succeeded > 1 {
		t.Errorf("BREAK-02 CONFIRMED: %d deductions of ₹100 succeeded against a ₹100 wallet — "+
			"two orders shipped, one payment collected", succeeded)
	}
	if balance != ledger {
		t.Errorf("BREAK-02 CONFIRMED: balance (%d paise) != ledger net (%d paise) — "+
			"the ledger is no longer reconcilable against the wallet", balance, ledger)
	}
	if succeeded <= 1 && balance == ledger {
		t.Fatalf("expected a lost update across instances; none observed")
	}
}

// ===========================================================================
// BREAK-03 — A single top-up of ₹500 is silently destroyed by a concurrent
// deduction on another instance (read-modify-write with absolute overwrite).
// ===========================================================================
func TestBreak03_TwoInstances_TopUpLost(t *testing.T) {
	s := newStores()
	setup := service.NewWalletService(s.wallets, s.txns, s.idemp)
	ctx := context.Background()

	wallet, err := setup.CreateWallet(ctx, "LostTopUpUser")
	if err != nil {
		t.Fatalf("create wallet: %v", err)
	}
	if _, err := setup.TopUp(ctx, wallet.ID, 20000); err != nil { // ₹200 opening balance
		t.Fatalf("topup: %v", err)
	}

	barrier := newBarrierWalletRepo(s.wallets, 2)
	podA := service.NewWalletService(barrier, s.txns, s.idemp)
	podB := service.NewWalletService(barrier, s.txns, s.idemp)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = podA.TopUp(ctx, wallet.ID, 50000) }()              // customer adds ₹500
	go func() { defer wg.Done(); _, _, _ = podB.Deduct(ctx, wallet.ID, 10000, "ord-1") }() // order deducts ₹100
	wg.Wait()
	barrier.disarm()

	balance := storedBalancePaise(t, s, wallet.ID)
	ledger := ledgerNetPaise(t, s, wallet.ID)
	t.Logf("stored balance=%d paise  ledger net=%d paise  (expected 60000)", balance, ledger)

	if balance == 60000 {
		t.Fatalf("expected a lost update; balance is correct (%d)", balance)
	}
	t.Errorf("BREAK-03 CONFIRMED: balance is %d paise, expected 60000. Ledger says %d paise. "+
		"Either the customer's ₹500 top-up or the ₹100 debit was silently overwritten", balance, ledger)
}

// ===========================================================================
// BREAK-04 — Idempotency is not exactly-once when the idempotency store is
// degraded. Set() failure is logged at WARN and swallowed:
//
//	internal/service/wallet_service.go:288-296
//
// The deduction is already applied, so the next retry of the SAME order key
// deducts a second time. No compensating action, no alerting signal.
// ===========================================================================
func TestBreak04_IdempotencyStoreWriteFailure_CausesDoubleDeduction(t *testing.T) {
	s := newStores()
	degraded := &failingSetIdempotencyStore{
		IdempotencyStore: s.idemp,
		setErr:           fmt.Errorf("redis: WRITE failed (simulated)"),
	}
	svc := service.NewWalletService(s.wallets, s.txns, degraded)
	ctx := context.Background()

	wallet, err := svc.CreateWallet(ctx, "DegradedIdempUser")
	if err != nil {
		t.Fatalf("create wallet: %v", err)
	}
	if _, err := svc.TopUp(ctx, wallet.ID, 50000); err != nil {
		t.Fatalf("topup: %v", err)
	}

	// The Order Service places order ORD-1; the HTTP response is lost, so it retries.
	if _, replay, err := svc.Deduct(ctx, wallet.ID, 10000, "ORD-1"); err != nil || replay {
		t.Fatalf("first deduct: err=%v replay=%v", err, replay)
	}
	_, replay, err := svc.Deduct(ctx, wallet.ID, 10000, "ORD-1") // identical retry
	if err != nil {
		t.Fatalf("retry deduct: %v", err)
	}

	balance := storedBalancePaise(t, s, wallet.ID)
	t.Logf("replay flag on retry=%v  balance=%d paise (expected 40000)", replay, balance)

	if replay || balance != 40000 {
		t.Errorf("BREAK-04 CONFIRMED: one logical order ORD-1 was charged twice "+
			"(balance %d paise, expected 40000). The service returned success both times "+
			"and only logged a WARN when the idempotency record could not be persisted", balance)
	} else {
		t.Fatalf("expected a double deduction under a degraded idempotency store")
	}
}

// ===========================================================================
// BREAK-05 — Concurrent retries of the same idempotency key double-charge
// across instances. The lock that protects the idempotency check
//
//	internal/service/wallet_service.go:198-220
//
// is process-local, so it does not serialise anything in a multi-pod
// deployment. The idempotency store has no unique-constraint / SETNX semantics
// (Set overwrites: internal/storage/memory/idempotency_store.go:41).
// ===========================================================================
func TestBreak05_TwoInstances_SameIdempotencyKey_DoubleDeduction(t *testing.T) {
	s := newStores()
	setup := service.NewWalletService(s.wallets, s.txns, s.idemp)
	ctx := context.Background()

	wallet, err := setup.CreateWallet(ctx, "IdempRaceUser")
	if err != nil {
		t.Fatalf("create wallet: %v", err)
	}
	if _, err := setup.TopUp(ctx, wallet.ID, 50000); err != nil {
		t.Fatalf("topup: %v", err)
	}

	idempBarrier := newBarrierIdempotencyStore(s.idemp, 2)
	podA := service.NewWalletService(s.wallets, s.txns, idempBarrier)
	podB := service.NewWalletService(s.wallets, s.txns, idempBarrier)

	var wg sync.WaitGroup
	replays := make([]bool, 2)
	errs := make([]error, 2)
	for i, pod := range []service.WalletService{podA, podB} {
		wg.Add(1)
		go func(i int, pod service.WalletService) {
			defer wg.Done()
			_, replay, err := pod.Deduct(ctx, wallet.ID, 10000, "ORD-SAME-KEY")
			replays[i], errs[i] = replay, err
		}(i, pod)
	}
	wg.Wait()
	idempBarrier.disarm()

	balance := storedBalancePaise(t, s, wallet.ID)
	txns, _ := s.txns.GetByWalletID(ctx, wallet.ID)
	debits := 0
	for _, tx := range txns {
		if tx.Type == domain.TransactionTypeDebit && tx.ReferenceID == "ORD-SAME-KEY" {
			debits++
		}
	}
	t.Logf("replays=%v errs=%v balance=%d paise  debit rows for ORD-SAME-KEY=%d", replays, errs, balance, debits)

	if debits > 1 {
		t.Errorf("BREAK-05 CONFIRMED: %d DEBIT ledger rows carry the same idempotency key "+
			"ORD-SAME-KEY (balance %d paise, expected 40000) — exactly-once is not guaranteed "+
			"outside a single process", debits, balance)
	} else {
		t.Fatalf("expected concurrent cross-instance replay to double-charge; got %d debit rows", debits)
	}
}

// ===========================================================================
// BREAK-06 — Idempotency key is not bound to the request payload.
// The stored record keeps only the transaction ID
//
//	internal/service/wallet_service.go:283-287
//
// and the replay path ignores the incoming amount entirely (it returns before
// the amount is ever compared). Replaying a key with a DIFFERENT amount returns
// 200 OK "already processed" — the caller is told a ₹5,000 debit settled when
// only ₹100 was ever taken. Correct behaviour is 409/422 on key reuse with a
// different payload.
// ===========================================================================
func TestBreak06_SameKeyDifferentAmount_SilentlyReportsSuccess(t *testing.T) {
	srv, s := newServer(t)
	walletID := mustCreateWallet(t, srv.URL, "KeyReuseUser")
	postTopUp(t, srv.URL, walletID, 10000) // ₹10,000

	status, body := postDeduct(t, srv.URL, walletID, "ORD-42", 100)
	if status != http.StatusOK {
		t.Fatalf("first deduct: status=%d body=%s", status, body)
	}

	// Same key, wildly different amount.
	status, body = postDeduct(t, srv.URL, walletID, "ORD-42", 5000)
	var resp struct {
		Transaction *struct {
			ID     string  `json:"id"`
			Amount float64 `json:"amount"`
		} `json:"transaction"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &resp)

	balance := storedBalancePaise(t, s, walletID)
	t.Logf("status=%d message=%q transaction=%v balance=%d paise", status, resp.Message, resp.Transaction, balance)

	if status == http.StatusOK {
		t.Errorf("BREAK-06 CONFIRMED: POST /deduct with key ORD-42 and amount ₹5000 returned "+
			"HTTP 200 %q while only ₹100 was debited (balance %d paise). Key reuse with a "+
			"different payload must be rejected (409/422), not reported as success",
			resp.Message, balance)
	}
	if resp.Transaction == nil {
		t.Errorf("BREAK-06 (b) CONFIRMED: the replay response carries no transaction object — " +
			"a retrying Order Service cannot recover the original transaction ID, so it cannot " +
			"reconcile or attach the payment reference to the order")
	}
}

// ===========================================================================
// BREAK-07 — No write atomicity between the balance UPDATE and the ledger
// INSERT. A fault after
//
//	internal/service/wallet_service.go:243 (UpdateBalance)
//
// but before
//
//	internal/service/wallet_service.go:263 (txnRepo.Create)
//
// leaves money debited with no ledger row and no idempotency record. The
// hand-rolled rollback at :271 does not run on a crash/panic path, and there is
// no outbox, no WAL, no reconciliation job.
// ===========================================================================
func TestBreak07_CrashBetweenBalanceUpdateAndLedgerInsert_LosesMoney(t *testing.T) {
	s := newStores()
	crashy := &panicOnceTxnRepo{TransactionRepository: s.txns, enabled: true}
	svc := service.NewWalletService(s.wallets, s.txns, s.idemp)
	ctx := context.Background()

	wallet, err := svc.CreateWallet(ctx, "CrashUser")
	if err != nil {
		t.Fatalf("create wallet: %v", err)
	}
	if _, err := svc.TopUp(ctx, wallet.ID, 50000); err != nil { // ₹500
		t.Fatalf("topup: %v", err)
	}

	// Same stores, but the ledger writer faults once — as it would if the pod
	// were killed (OOM / SIGKILL / node eviction) at that instant.
	crashSvc := service.NewWalletService(s.wallets, crashy, s.idemp)

	func() {
		defer func() {
			if rec := recover(); rec != nil {
				t.Logf("recovered simulated crash: %v (chi's middleware.Recoverer does exactly this in production)", rec)
			}
		}()
		_, _, _ = crashSvc.Deduct(ctx, wallet.ID, 10000, "ORD-CRASH")
	}()

	balance := storedBalancePaise(t, s, wallet.ID)
	ledger := ledgerNetPaise(t, s, wallet.ID)
	t.Logf("after crash: balance=%d paise  ledger net=%d paise", balance, ledger)

	if balance != ledger {
		t.Errorf("BREAK-07 CONFIRMED: balance %d paise vs ledger net %d paise — ₹%.2f was debited "+
			"with no ledger entry. The audit trail can never explain the missing money",
			balance, ledger, float64(ledger-balance)/100)
	} else {
		t.Fatalf("expected balance/ledger divergence after the simulated crash")
	}

	// Worse: no idempotency record was written either, so the Order Service's
	// retry is treated as a brand-new request and debits a SECOND time.
	crashy.enabled = false
	if _, replay, err := svc.Deduct(ctx, wallet.ID, 10000, "ORD-CRASH"); err != nil {
		t.Fatalf("retry after crash: %v", err)
	} else if !replay {
		after := storedBalancePaise(t, s, wallet.ID)
		t.Errorf("BREAK-07 (b) CONFIRMED: the retry of ORD-CRASH was NOT treated as a replay and "+
			"debited again (balance now %d paise) — one order, two charges, one ledger row", after)
	}
}

// ===========================================================================
// BREAK-08 — /topup has no idempotency at all. A retried top-up (the customer's
// browser retries, or the PSP webhook is redelivered — both routine) credits
// the wallet twice. The assignment only mandated idempotency on /deduct, but
// unbounded free credit on the money-in path is the more expensive asymmetry.
// ===========================================================================
func TestBreak08_TopUpIsNotIdempotent(t *testing.T) {
	srv, s := newServer(t)
	walletID := mustCreateWallet(t, srv.URL, "TopUpRetryUser")

	// Identical request sent twice — indistinguishable from a client retry.
	postTopUp(t, srv.URL, walletID, 500)
	postTopUp(t, srv.URL, walletID, 500)

	balance := storedBalancePaise(t, s, walletID)
	txns, _ := s.txns.GetByWalletID(context.Background(), walletID)
	t.Logf("balance=%d paise  credit rows=%d", balance, len(txns))

	if balance != 50000 {
		t.Errorf("BREAK-08 CONFIRMED: a duplicated ₹500 top-up credited the wallet twice "+
			"(balance %d paise, %d ledger rows). /topup accepts no Idempotency-Key and the "+
			"ledger's reference_id is a fresh random UUID per call "+
			"(internal/service/wallet_service.go:147), so duplicates are undetectable after the fact",
			balance, len(txns))
	} else {
		t.Fatalf("expected duplicate credit")
	}
}

// ===========================================================================
// BREAK-09 — The ledger has no uniqueness or immutability guarantees. The
// repository contract is a bare append (internal/domain/repository.go:24) and
// the in-memory implementation appends unconditionally
// (internal/storage/memory/transaction_store.go:29): duplicate primary keys and
// duplicate order references are both accepted. There is no correction/reversal
// entry type and no double-entry pairing.
// ===========================================================================
func TestBreak09_LedgerAcceptsDuplicatePrimaryKeyAndReference(t *testing.T) {
	s := newStores()
	ctx := context.Background()

	tx := &domain.Transaction{
		ID:          "txn-duplicate",
		WalletID:    "wallet-1",
		Amount:      10000,
		Type:        domain.TransactionTypeDebit,
		ReferenceID: "ORD-1",
	}
	if err := s.txns.Create(ctx, tx); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	err := s.txns.Create(ctx, tx) // byte-identical row, same ID, same reference
	rows, _ := s.txns.GetByWalletID(ctx, "wallet-1")

	t.Logf("second insert err=%v  rows=%d", err, len(rows))
	if err == nil && len(rows) == 2 {
		t.Errorf("BREAK-09 CONFIRMED: the ledger accepted a second row with the same primary key "+
			"(%q) and the same reference_id (%q). Nothing in the model prevents duplicate or "+
			"conflicting ledger entries — no PK, no UNIQUE(wallet_id, reference_id), no append-only "+
			"enforcement beyond convention", tx.ID, tx.ReferenceID)
	} else {
		t.Fatalf("expected the duplicate insert to be accepted; err=%v rows=%d", err, len(rows))
	}
}

// ===========================================================================
// BREAK-10 — Unbounded per-wallet mutex map keyed by unvalidated user input.
// Deduct takes the lock BEFORE checking that the wallet exists:
//
//	internal/service/wallet_service.go:198  mu := s.getWalletMutex(walletID)
//	internal/service/wallet_service.go:222  wallet, err := s.walletRepo.GetByID(...)
//
// Entries are never evicted (sync.Map, no Delete anywhere), so any unauthenticated
// caller can grow the map without bound — a slow-burn memory exhaustion vector.
// ===========================================================================
func TestBreak10_MutexMapGrowsFromNonexistentWallets(t *testing.T) {
	s := newStores()
	svc := service.NewWalletService(s.wallets, s.txns, s.idemp)
	ctx := context.Background()

	const attempts = 20000
	for i := 0; i < attempts; i++ {
		// Every one of these returns 404 wallet-not-found.
		_, _, _ = svc.Deduct(ctx, fmt.Sprintf("does-not-exist-%d", i), 10000, fmt.Sprintf("k-%d", i))
	}

	count := countWalletMutexes(t, svc)
	t.Logf("mutex entries retained after %d failed deducts against nonexistent wallets: %d", attempts, count)
	if count < attempts {
		t.Fatalf("expected the map to retain one mutex per attempted wallet id, got %d", count)
	}
	t.Errorf("BREAK-10 CONFIRMED: %d mutexes are retained for wallets that never existed. "+
		"The map is keyed on caller-supplied path input, is populated before the existence check, "+
		"and is never pruned", count)
}

// countWalletMutexes reads the unexported walletMu sync.Map by address.
// Read-only reflection — the production code is untouched.
func countWalletMutexes(t *testing.T, svc service.WalletService) int {
	t.Helper()
	v := reflect.ValueOf(svc).Elem().FieldByName("walletMu")
	m := (*sync.Map)(unsafe.Pointer(v.UnsafeAddr()))
	n := 0
	m.Range(func(_, _ any) bool { n++; return true })
	return n
}

// ===========================================================================
// BREAK-11 — Idempotency records are retained forever with no TTL and no
// eviction (internal/storage/memory/idempotency_store.go). Combined with
// BREAK-10 this is the second unbounded, caller-controlled allocation path.
// Also documents the reviewer-facing fact that the store is per-process: a
// restart wipes every idempotency record AND every rupee ever topped up.
// ===========================================================================
func TestBreak11_IdempotencyRecordsNeverExpire_AndRestartLosesAllMoney(t *testing.T) {
	s := newStores()
	svc := service.NewWalletService(s.wallets, s.txns, s.idemp)
	ctx := context.Background()

	wallet, err := svc.CreateWallet(ctx, "RestartUser")
	if err != nil {
		t.Fatalf("create wallet: %v", err)
	}
	if _, err := svc.TopUp(ctx, wallet.ID, 100000); err != nil {
		t.Fatalf("topup: %v", err)
	}
	if _, _, err := svc.Deduct(ctx, wallet.ID, 10000, "ORD-TTL"); err != nil {
		t.Fatalf("deduct: %v", err)
	}

	rec, found, _ := s.idemp.Get(ctx, wallet.ID+":ORD-TTL")
	if !found {
		t.Fatalf("expected an idempotency record")
	}
	t.Logf("idempotency record persisted with CreatedAt=%v and no expiry field is ever consulted", rec.CreatedAt)
	t.Errorf("BREAK-11 CONFIRMED: idempotency records carry CreatedAt but nothing reads it — " +
		"no TTL, no sweeper, no bound. Retention grows linearly with lifetime order volume")

	// "Restart" the service: fresh stores, same code path.
	fresh := memory.NewWalletStore()
	if _, err := fresh.GetByID(ctx, wallet.ID); err == nil {
		t.Fatalf("expected the wallet to be gone after a restart")
	}
	t.Errorf("BREAK-11 (b) CONFIRMED: storage is process memory only (cmd/api/main.go:39-41). " +
		"A pod restart destroys every wallet balance and the entire ledger. " +
		"Deliverable #2 of the assignment (DB schema / data model with sensible constraints) " +
		"has no implementation behind it")
}
