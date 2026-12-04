package broadcast

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	tronpb "github.com/fbsobreira/gotron-sdk/pkg/proto/core"
	sol "github.com/gagliardetto/solana-go"
	"google.golang.org/protobuf/proto"
)

func TestConfirmedSolanaForkCanResumeExpiryScanAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s := service(t, path)
	keys := make([]ed25519.PrivateKey, 2)
	for i := range keys {
		_, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = k
	}
	net := Network{Family: Solana, FeePayers: []string{sol.PublicKeyFromBytes(keys[0].Public().(ed25519.PublicKey)).String()}}
	s.cfg.Networks["dev"] = net
	origin := sol.Hash{27}
	in := solRequest(keys, origin)
	var missing atomic.Bool
	rpc := rpcServer(t, func(method string, args []json.RawMessage) (any, *rpcError) {
		switch method {
		case "getSignatureStatuses":
			var st any
			if !missing.Load() {
				st = map[string]any{"slot": 140, "confirmationStatus": "confirmed"}
			}
			return map[string]any{"value": []any{st}}, nil
		case "getTransaction":
			return nil, nil
		case "getLatestBlockhash":
			return map[string]any{"context": map[string]int{"slot": 100}, "value": map[string]any{"blockhash": origin.String(), "lastValidBlockHeight": 150}}, nil
		case "getBlockHeight":
			return 181, nil
		case "isBlockhashValid":
			return map[string]any{"value": false}, nil
		case "getSlot":
			return 180, nil
		case "getBlock":
			var slot int
			if err := json.Unmarshal(args[0], &slot); err != nil {
				t.Fatal(err)
			}
			hash := func(n int) string {
				if n == 100 {
					return origin.String()
				}
				return fmt.Sprint(n)
			}
			return map[string]any{"blockhash": hash(slot), "previousBlockhash": hash(slot - 1), "parentSlot": slot - 1, "blockHeight": slot, "signatures": []string{}}, nil
		}
		t.Errorf("unexpected %s", method)
		return nil, &rpcError{-32601, "unsupported"}
	})
	registerFixture(t, s, "dev", "rpc", rpc.URL)
	code, reply := request(s, "POST", "/solana/transactions", "test-token", in)
	if code != 202 {
		t.Fatal(code, reply)
	}
	sig := reply["signature"].(string)
	drive(t, s)
	missing.Store(true)
	drive(t, s)
	view := must(s.Store.lookup(t.Context(), "merchant", Solana, "dev", sig))
	if view.State != "CONFIRMING" || !bytes.Contains(view.Evidence, []byte("historyCursor")) {
		t.Fatal(view)
	}
	s = service(t, path)
	s.cfg.Networks["dev"] = net
	for range 10 {
		drive(t, s)
		view = must(s.Store.lookup(t.Context(), "merchant", Solana, "dev", sig))
		if view.State == "CLOSED" {
			break
		}
	}
	if view.State != "CLOSED" || view.Outcome != "EXPIRED" || view.Reason != "BLOCKHASH_EXPIRED" || eventCount(t, s, "solana.resign_required") != 0 || eventCount(t, s, "transaction.closed") != 1 {
		t.Fatal(view)
	}
}

func TestTronWeightCorrectionReusesTask(t *testing.T) {
	s := service(t, filepath.Join(t.TempDir(), "db"))
	f := newNativeFixture(t, Tron)
	s.cfg.Networks["tron"] = Network{Family: Tron}
	url := "/networks/tron/transactions"
	code, first := request(s, "POST", url, "test-token", f.in)
	if code != 202 {
		t.Fatal(first)
	}
	var tx tronpb.Transaction
	if err := proto.Unmarshal(must(hex.DecodeString(f.in.Raw)), &tx); err != nil {
		t.Fatal(err)
	}
	tx.Signature = append(tx.Signature, bytes.Repeat([]byte{1}, 65))
	signed := NativeRequest{Raw: hex.EncodeToString(must(proto.Marshal(&tx)))}
	if code, _ = request(s, "POST", url, "test-token", signed); code != 409 {
		t.Fatal(code)
	}
	if _, err := s.Store.db.Exec("UPDATE tasks SET state='TRACKING',reason='TRON_SIGNATURE_WEIGHT_INSUFFICIENT' WHERE id=?", first["taskId"]); err != nil {
		t.Fatal(err)
	}
	code, updated := request(s, "POST", url, "test-token", signed)
	if code != 202 || updated["txHash"] != first["txHash"] || updated["taskId"] != first["taskId"] {
		t.Fatal(code, updated)
	}
	for _, body := range []NativeRequest{signed, f.in} {
		if code, _ = request(s, "POST", url, "test-token", body); code != 200 {
			t.Fatal(code)
		}
	}
	stored := must(s.Store.lookup(t.Context(), "merchant", Tron, "tron", f.v.Hash))
	if len(stored.Versions) != 1 || stored.Versions[0].Raw != signed.Raw {
		t.Fatal(stored)
	}
}

func TestCallbackClientsProgressIndependently(t *testing.T) {
	s := service(t, filepath.Join(t.TempDir(), "db"))
	slowStarted, release, fastDone := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(slowStarted); <-release; w.WriteHeader(204) }))
	defer slow.Close()
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-slowStarted
		fastDone <- struct{}{}
		w.WriteHeader(204)
	}))
	defer fast.Close()
	s.cfg.Clients = []Client{{Name: "slow", Webhook: slow.URL}, {Name: "fast", Webhook: fast.URL}}
	for i, c := range s.cfg.Clients {
		task, v, err := decodeEVM(rawEVM(must(crypto.GenerateKey()), uint64(i), 1))
		if err != nil {
			t.Fatal(err)
		}
		task.Owner = c.Name
		if _, _, err = s.Store.submit(t.Context(), task, v); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	defer func() { close(release); cancel(); <-done }()
	select {
	case <-fastDone:
	case <-time.After(3 * time.Second):
		t.Fatal("slow receiver blocked healthy receiver")
	}
}

func TestRetryHintsAndAcknowledgements(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for hint, want := range map[string]time.Duration{"20": 20 * time.Second, "invalid": 2 * time.Second, "0": 2 * time.Second, "9999999999999": 24 * time.Hour, now.Add(time.Minute).Format(http.TimeFormat): time.Minute} {
		if got := webhookRetryDelay(1, hint, now); got != want {
			t.Errorf("%s: %s", hint, got)
		}
	}
	for msg, want := range map[string]string{"Already known transaction": "ALREADY_KNOWN", "AlreadyKnown": "ALREADY_KNOWN", "Transaction simulation failed: This transaction has already been processed": "ALREADY_KNOWN", "execution reverted: already processed": "REJECTED", "nonce too low": "REJECTED"} {
		if got := classify(&rpcError{-32000, msg}); got.state != want {
			t.Errorf("%s: %v", msg, got)
		}
	}
}

func TestScheduledFeeCapUsesObservedBaseFee(t *testing.T) {
	service := service(t, filepath.Join(t.TempDir(), "db"))
	task, candidate, err := decodeEVM(rawEVM(must(crypto.GenerateKey()), 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	task.Active, task.Versions = candidate.Hash, []Version{candidate}
	task.Created = time.Now().Add(-3 * time.Minute)
	for _, tc := range []struct {
		baseFee         string
		force, wantBump bool
	}{
		{"0x64", false, false}, // The signed fee cap equals the block's base fee.
		{"0x65", false, true},
		{"0x65", true, false},
		{"", false, false}, // A pre-London block has no base fee.
	} {
		node := rpcServer(t, func(method string, args []json.RawMessage) (any, *rpcError) {
			switch method {
			case "eth_getTransactionReceipt", "eth_getTransactionByHash":
				return nil, nil
			case "eth_getTransactionCount":
				return "0x0", nil
			case "eth_getBlockByNumber":
				header := map[string]string{"number": "0x1", "hash": fmt.Sprintf("0x%064x", 1)}
				if tc.baseFee != "" {
					header["baseFeePerGas"] = tc.baseFee
				}
				return header, nil
			default:
				t.Errorf("unexpected RPC method %s", method)
				return nil, &rpcError{-32601, "unknown method"}
			}
		})
		task.Force = tc.force
		got, err := service.observeEVM(t.Context(), Endpoint{secret: endpointSecret{URL: node.URL}}, &task)
		if err != nil || got.bump != tc.wantBump || got.send == tc.wantBump {
			t.Fatalf("base fee %q, force %t: update %+v, err %v", tc.baseFee, tc.force, got, err)
		}
	}
}

func TestLegacySolanaExpiryClosesOnceOnUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "expiry.db")
	s := service(t, path)
	ctx := t.Context()
	_, err := s.Store.db.ExecContext(ctx, `
		INSERT INTO tasks(id,owner_id,family,network,sender,payment,state,active,reason,evidence)
		VALUES('task','merchant','solana','dev','payer','order','RESIGN_REQUIRED','sig','BLOCKHASH_EXPIRED','{"signature":"sig"}');
		INSERT INTO versions(network,hash,task,raw,state,blockhash,intent,context_slot,last_valid,auth)
		VALUES('dev','sig','task','raw','RESIGN_REQUIRED','blockhash','intent',100,150,'[]');
		INSERT INTO outbox(id,owner_id,task,name,revision,payload)
		VALUES('old','merchant','task','solana.resign_required',1,'{}');
		PRAGMA user_version=1;`)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		reopened := service(t, path)
		var payload []byte
		err := reopened.Store.db.QueryRow("SELECT payload FROM outbox WHERE name='transaction.closed' AND sent IS NULL").Scan(&payload)
		if err != nil {
			t.Fatal(err)
		}
		var snapshot Task
		if err := json.Unmarshal(payload, &snapshot); err != nil {
			t.Fatal(err)
		}
		if snapshot.State != "CLOSED" || snapshot.Outcome != "EXPIRED" || snapshot.Reason != "BLOCKHASH_EXPIRED" ||
			snapshot.Revision != 2 || snapshot.Execution != "" || !snapshot.Next.IsZero() ||
			len(snapshot.Versions) != 1 || snapshot.Versions[0].State != "EXPIRED" ||
			eventCount(t, reopened, "solana.resign_required") != 0 || eventCount(t, reopened, "transaction.closed") != 1 {
			t.Fatalf("unexpected migration result: %s", payload)
		}
		if _, _, err := reopened.claim(ctx); err != notFound {
			t.Fatalf("expired task was schedulable: %v", err)
		}
	}
}

func TestRetentionPrunesPollingClientsByClosedAtAndRetainsPendingWebhooks(t *testing.T) {
	ctx := t.Context()
	v3Path := filepath.Join(t.TempDir(), "v3.db")
	rawDB := must(sql.Open("sqlite", v3Path))
	legacyTasks := strings.Replace(tasksDDL, ", closed_at integer", "", 1)
	legacySchema := strings.Replace(schema, "CREATE INDEX IF NOT EXISTS tasks_closed_retention ON tasks(coalesce(closed_at,created), id) WHERE state='CLOSED';\n", "CREATE INDEX IF NOT EXISTS tasks_due ON tasks(due) WHERE state<>'CLOSED';\n", 1)
	if _, err := rawDB.ExecContext(ctx, legacyTasks+legacySchema+`
		INSERT INTO tasks(id,owner_id,family,network,sender,nonce,state,active,outcome,created,due)
		VALUES('legacy-closed','merchant','evm','1','0x1','0','CLOSED','0xaaa','INCLUDED',1000,0);
		PRAGMA user_version=3;`); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded := service(t, v3Path)
	var closedAt int64
	var hasLegacyDueIdx bool
	if err := upgraded.Store.db.QueryRowContext(ctx, "SELECT closed_at FROM tasks WHERE id='legacy-closed'").Scan(&closedAt); err != nil || closedAt != 1000 {
		t.Fatalf("expected closed_at backfilled to 1000, got %d err=%v", closedAt, err)
	}
	if err := upgraded.Store.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='tasks_due')").Scan(&hasLegacyDueIdx); err != nil || hasLegacyDueIdx {
		t.Fatalf("expected redundant tasks_due dropped, got %t err=%v", hasLegacyDueIdx, err)
	}
	planRows, err := upgraded.Store.db.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT id FROM tasks WHERE state='CLOSED' AND coalesce(closed_at,created)<? ORDER BY coalesce(closed_at,created), id LIMIT ?", 2000, 10)
	if err != nil {
		t.Fatal(err)
	}
	var planLines []string
	for planRows.Next() {
		var id, parent, notused int
		var detail string
		if err := planRows.Scan(&id, &parent, &notused, &detail); err != nil {
			planRows.Close()
			t.Fatal(err)
		}
		planLines = append(planLines, detail)
	}
	planRows.Close()
	planText := strings.Join(planLines, " | ")
	if !strings.Contains(planText, "USING INDEX tasks_closed_retention") || strings.Contains(planText, "USE TEMP B-TREE") {
		t.Fatalf("expected retention query to use tasks_closed_retention without temp sort, got %q", planText)
	}

	s := service(t, filepath.Join(t.TempDir(), "retention.db"))
	s.cfg.RetentionHours = 24
	s.cfg.Clients = []Client{
		{Name: "polling", Token: "poll-token"},
		{Name: "webhook", Token: "hook-token", Webhook: "https://callback.example/events"},
	}
	now := time.Now()
	oldTime := now.Add(-72 * time.Hour).UnixMilli()
	oldClosed := now.Add(-25 * time.Hour).UnixMilli()
	recentClosed := now.Add(-1 * time.Hour).UnixMilli()

	submitClosed := func(owner string, nonce uint64, createdMs, closedMs int64) Task {
		task, v, err := decodeEVM(rawEVM(must(crypto.GenerateKey()), nonce, 1))
		if err != nil {
			t.Fatal(err)
		}
		task.Owner = owner
		task, _, err = s.Store.submit(ctx, task, v)
		if err != nil {
			t.Fatal(err)
		}
		claimed, token, err := s.claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.finish(ctx, claimed, token, update{state: "CLOSED", outcome: "EXPIRED", reason: "TRACKING_DEADLINE"}); err != nil {
			t.Fatal(err)
		}
		if _, err = s.Store.db.ExecContext(ctx, "INSERT INTO force_audit(task,actor,reason) VALUES(?,'test','audit')", task.ID); err != nil {
			t.Fatal(err)
		}
		if _, err = s.Store.db.ExecContext(ctx, "UPDATE tasks SET created=?, closed_at=? WHERE id=?", createdMs, closedMs, task.ID); err != nil {
			t.Fatal(err)
		}
		return task
	}

	pollOld := submitClosed("polling", 1, oldTime, oldClosed)
	pollRecent := submitClosed("polling", 2, oldTime, recentClosed)
	hookUnsent := submitClosed("webhook", 3, oldTime, oldClosed)

	s.prune(ctx)

	taskExists := func(taskID string) bool {
		var ok bool
		if err := s.Store.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM tasks WHERE id=?)", taskID).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if taskExists(pollOld.ID) {
		t.Fatal("expected polling-client closed task older than retention cutoff to be pruned")
	}
	if !taskExists(pollRecent.ID) {
		t.Fatal("expected task created 72h ago but closed 1h ago to be retained by closed_at")
	}
	if !taskExists(hookUnsent.ID) {
		t.Fatal("expected webhook-client task with unsent outbox event to be retained")
	}

	if _, err := s.Store.db.ExecContext(ctx, "UPDATE outbox SET sent=? WHERE task=?", oldClosed, hookUnsent.ID); err != nil {
		t.Fatal(err)
	}
	s.prune(ctx)
	if taskExists(hookUnsent.ID) {
		t.Fatal("expected webhook-client task to be pruned once outbox events are sent and past cutoff")
	}
}

func TestWorkerPoolDispatchesAroundSlowObservationWithoutHoLBlocking(t *testing.T) {
	st := must(Open(t.Context(), filepath.Join(t.TempDir(), "workers.db")))
	t.Cleanup(st.Close)
	s := must(New(Config{
		Workers: 4,
		Networks: map[string]Network{
			"1": {Family: EVM},
			"2": {Family: EVM},
		},
		Clients: []Client{{Name: "merchant", Token: "test-token"}},
	}, st, make([]byte, 32)))

	slowEntered := make(chan struct{})
	releaseSlow := make(chan struct{})
	var slowOnce atomic.Bool
	slowRPC := rpcServer(t, func(method string, args []json.RawMessage) (any, *rpcError) {
		if slowOnce.CompareAndSwap(false, true) {
			close(slowEntered)
		}
		<-releaseSlow
		switch method {
		case "eth_getTransactionReceipt", "eth_getTransactionByHash":
			return nil, nil
		case "eth_getTransactionCount":
			return "0x0", nil
		case "eth_getBlockByNumber":
			return map[string]any{"hash": "0x" + strings.Repeat("a", 64), "number": "0x1", "transactions": []string{}}, nil
		case "eth_sendRawTransaction":
			h, _ := strconv.Unquote(string(args[0]))
			_, v, _ := decodeEVM(h)
			return v.Hash, nil
		}
		return nil, &rpcError{-32601, "unsupported"}
	})
	var fastAccepted atomic.Int32
	fastAllInitial := make(chan struct{})
	fastExtra := make(chan struct{})
	fastRPC := rpcServer(t, func(method string, args []json.RawMessage) (any, *rpcError) {
		switch method {
		case "eth_getTransactionReceipt", "eth_getTransactionByHash":
			return nil, nil
		case "eth_getTransactionCount":
			return "0x0", nil
		case "eth_getBlockByNumber":
			return map[string]any{"hash": "0x" + strings.Repeat("b", 64), "number": "0x1", "transactions": []string{}}, nil
		case "eth_sendRawTransaction":
			rawStr, _ := strconv.Unquote(string(args[0]))
			_, v, err := decodeEVM(rawStr)
			if err != nil {
				t.Error(err)
				return nil, &rpcError{-32000, "bad tx"}
			}
			switch fastAccepted.Add(1) {
			case 3:
				close(fastAllInitial)
			case 4:
				close(fastExtra)
			}
			return v.Hash, nil
		}
		return nil, &rpcError{-32601, "unsupported"}
	})
	registerFixture(t, s, "1", "slow", slowRPC.URL)
	registerFixture(t, s, "2", "fast", fastRPC.URL)

	makeChainTx := func(chainID int64) (Task, Version) {
		key := must(crypto.GenerateKey())
		to := common.HexToAddress("0x1234")
		tx := types.NewTx(&types.DynamicFeeTx{
			ChainID: big.NewInt(chainID), Nonce: 0, Gas: 21000,
			GasFeeCap: big.NewInt(100), GasTipCap: big.NewInt(1), To: &to, Value: big.NewInt(1),
		})
		tx = must(types.SignTx(tx, types.LatestSignerForChainID(big.NewInt(chainID)), key))
		t0, v0, err := decodeEVM(hexutil.Encode(must(tx.MarshalBinary())))
		if err != nil {
			t.Fatal(err)
		}
		t0.Owner = "merchant"
		return t0, v0
	}

	slowTask, slowVer := makeChainTx(1)
	if _, _, err := s.Store.submit(t.Context(), slowTask, slowVer); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		ft, fv := makeChainTx(2)
		if _, _, err := s.Store.submit(t.Context(), ft, fv); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	defer func() {
		close(releaseSlow)
		cancel()
		<-done
	}()

	select {
	case <-slowEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("slow task was never scheduled")
	}
	select {
	case <-fastAllInitial:
	case <-time.After(time.Second):
		t.Fatalf("fast sibling tasks experienced head-of-line blocking behind slow task (accepted=%d)", fastAccepted.Load())
	}

	// Submit one more fast task while Worker 0 is STILL blocked inside slowRPC.
	extraTask, extraVer := makeChainTx(2)
	extraRaw := map[string]string{"rawTransaction": extraVer.Raw}
	_ = extraTask
	if code, body := request(s, "POST", "/EVM/transactions", "test-token", extraRaw); code != 202 {
		t.Fatalf("submit extra fast task: %d %v", code, body)
	}
	select {
	case <-fastExtra:
	case <-time.After(time.Second):
		t.Fatal("newly submitted fast task was not picked up while slow worker was blocked")
	}
}

func TestBroadcastPersistsAcceptedDeliveryWhenContextCancelsPostSend(t *testing.T) {
	s := service(t, filepath.Join(t.TempDir(), "cancel.db"))
	task, v, err := decodeEVM(rawEVM(must(crypto.GenerateKey()), 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	task.Owner = "merchant"
	task, _, err = s.Store.submit(t.Context(), task, v)
	if err != nil {
		t.Fatal(err)
	}
	claimed, token, err := s.claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fastServed := make(chan struct{})
	fastRPC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "jsonrpc": "2.0", "result": v.Hash})
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(fastServed)
	}))
	t.Cleanup(fastRPC.Close)
	slowRPC := rpcServer(t, func(method string, args []json.RawMessage) (any, *rpcError) {
		<-fastServed
		time.Sleep(25 * time.Millisecond)
		cancel()
		<-ctx.Done()
		return nil, &rpcError{-32603, "timed out"}
	})
	registerFixture(t, s, "1", "fast", fastRPC.URL)
	registerFixture(t, s, "1", "slow", slowRPC.URL)
	u, err := s.broadcast(ctx, &claimed, token, update{state: "TRACKING", send: true})
	if err != nil {
		t.Fatalf("broadcast failed to persist accepted delivery after ctx cancel: %v", err)
	}
	_ = u
	var acceptedCount int
	var verState string
	if err := s.Store.db.QueryRow("SELECT count(*) FROM deliveries WHERE task=? AND state='ACCEPTED'", claimed.ID).Scan(&acceptedCount); err != nil || acceptedCount != 1 {
		t.Fatalf("expected 1 ACCEPTED delivery persisted despite ctx cancel, got %d err=%v", acceptedCount, err)
	}
	if err := s.Store.db.QueryRow("SELECT state FROM versions WHERE task=?", claimed.ID).Scan(&verState); err != nil || verState != "PENDING" {
		t.Fatalf("expected version state PENDING, got %q err=%v", verState, err)
	}
}

func TestPreferChainViewBreaksTiesByResolvedAuthorizations(t *testing.T) {
	inc := included("0x1", "SUCCESS", map[string]string{"blockNumber": "0x1", "blockHash": "0x" + strings.Repeat("1", 64)})
	unresolved := &chainView{
		next: inc,
		task: Task{Versions: []Version{{Hash: "0x1", Authorizations: []Authorization{{Result: "UNKNOWN"}}}}},
	}
	resolved := &chainView{
		next: inc,
		task: Task{Versions: []Version{{Hash: "0x1", Authorizations: []Authorization{{Result: "APPLIED"}}}}},
	}
	if !preferChainView(resolved, unresolved) {
		t.Fatal("expected view with resolved EIP-7702 authorization result to win tie-break")
	}
	if preferChainView(unresolved, resolved) {
		t.Fatal("expected unresolved authorization view not to displace resolved view")
	}
}
