package stellar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// sentTransactionRecorder sits in front of sequencedFixtureHandler and
// keeps the base64 envelope of every sendTransaction request, so a test
// can assert what was actually signed and submitted, not only what the
// replayed response said.
type sentTransactionRecorder struct {
	next http.Handler

	mu   sync.Mutex
	sent []string
}

func (r *sentTransactionRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var envelope struct {
		Method string `json:"method"`
		Params struct {
			Transaction string `json:"transaction"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil && envelope.Method == "sendTransaction" {
		r.mu.Lock()
		r.sent = append(r.sent, envelope.Params.Transaction)
		r.mu.Unlock()
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	r.next.ServeHTTP(w, req)
}

func (r *sentTransactionRecorder) sentEnvelopes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sent...)
}

// TestStatementRegistry_ExtendStatementTTL covers ExtendStatementTTL's
// success path and both of its error returns.
//
// No live extend_statement_ttl call has been captured under
// testdata/stellar, and §8 forbids hand-invented RPC responses, so the
// success case replays the registry_anchor_* capture: the same contract,
// the same operator keypair, and the same sequence fetch → simulate →
// sign → submit → poll flow InvokeAndSubmit drives for any registry
// write. ExtendStatementTTL discards the invocation's return value, so
// nothing it asserts depends on the anchor-specific simulate result.
// What this test does pin is ExtendStatementTTL's own contribution —
// the function name and argument encoding it hands InvokeAndSubmit —
// by decoding the envelope actually sent to sendTransaction.
func TestStatementRegistry_ExtendStatementTTL(t *testing.T) {
	const (
		seq             = uint64(3)
		ledgers         = uint32(535680)
		anchorSendHash  = "83806937259d185c694da8e4efd7d8e7e859c8df235f8f77895f244c999068d3"
		networkTestnet  = "Test SDF Network ; September 2015"
		methodSimulate  = "simulateTransaction"
		methodSend      = "sendTransaction"
		methodLedger    = "getLedgerEntries"
		methodGetTx     = "getTransaction"
		fixtureAccount  = "registry_anchor_getledgerentries"
		fixtureSimulate = "registry_anchor_simulate"
		fixtureSend     = "registry_anchor_send"
		fixtureGetTx    = "registry_anchor_gettransaction"
	)

	operator, err := keypair.ParseFull(registryOperatorSeed)
	if err != nil {
		t.Fatalf("parse signer: %v", err)
	}

	tests := []struct {
		name     string
		signer   *keypair.Full
		fixtures map[string][]string
		// wantHash is the hash ExtendStatementTTL must return, error or not.
		wantHash string
		// checkErr asserts the returned error; nil means success is expected.
		checkErr func(t *testing.T, err error)
		// wantSent is how many envelopes must reach sendTransaction.
		wantSent int
	}{
		{
			name:   "success",
			signer: operator,
			fixtures: map[string][]string{
				methodLedger:   {fixtureAccount},
				methodSimulate: {fixtureSimulate},
				methodSend:     {fixtureSend},
				methodGetTx:    {fixtureGetTx},
			},
			wantHash: anchorSendHash,
			wantSent: 1,
		},
		{
			// A keypair.Full carries no address until it is parsed or
			// generated, so the zero value is the only *keypair.Full whose
			// Address() ScvAddress rejects. It must fail before any RPC call
			// is made, which the empty fixture map enforces: any request
			// would be answered with HTTP 500.
			name:     "signer address cannot be encoded",
			signer:   &keypair.Full{},
			fixtures: map[string][]string{},
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				if !strings.Contains(err.Error(), "statement_registry: extend_statement_ttl: ") ||
					!strings.Contains(err.Error(), "decode strkey address") {
					t.Fatalf("error = %q, want it to name extend_statement_ttl and the strkey decode failure", err)
				}
			},
		},
		{
			// The simulation ran and rejected the call (the recorded
			// "Could not unmarshal transaction" shape). Nothing was
			// submitted, so there is no hash.
			name:   "simulation rejects the call",
			signer: operator,
			fixtures: map[string][]string{
				methodLedger:   {fixtureAccount},
				methodSimulate: {"simulate_transaction_error"},
			},
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				var simErr *ErrSimulationFailed
				if !errors.As(err, &simErr) {
					t.Fatalf("error = %v, want errors.As *ErrSimulationFailed", err)
				}
				if !strings.HasPrefix(err.Error(), "statement_registry: extend_statement_ttl: ") {
					t.Errorf("error = %q, want it prefixed with statement_registry: extend_statement_ttl", err)
				}
			},
		},
		{
			// The RPC node rejected the submission at the JSON-RPC level
			// (the recorded invalid_xdr shape): the envelope was built,
			// signed and sent, and the error must still surface as a
			// matchable *RPCError.
			name:   "submission rejected by rpc",
			signer: operator,
			fixtures: map[string][]string{
				methodLedger:   {fixtureAccount},
				methodSimulate: {fixtureSimulate},
				methodSend:     {"send_transaction_error"},
			},
			wantSent: 1,
			checkErr: func(t *testing.T, err error) {
				t.Helper()
				var rpcErr *RPCError
				if !errors.As(err, &rpcErr) {
					t.Fatalf("error = %v, want errors.As *RPCError", err)
				}
				if rpcErr.Code != -32602 {
					t.Errorf("RPCError.Code = %d, want -32602 (the recorded invalid_xdr response)", rpcErr.Code)
				}
				if !strings.HasPrefix(err.Error(), "statement_registry: extend_statement_ttl: ") {
					t.Errorf("error = %q, want it prefixed with statement_registry: extend_statement_ttl", err)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler, err := sequencedFixtureHandler(tc.fixtures)
			if err != nil {
				t.Fatalf("build fixture handler: %v", err)
			}
			recorder := &sentTransactionRecorder{next: handler}
			srv := httptest.NewServer(recorder)
			t.Cleanup(srv.Close)

			registry := NewStatementRegistry(NewClient(srv.URL, nil), realRegistryContractID, networkTestnet)
			hash, err := registry.ExtendStatementTTL(context.Background(), tc.signer, seq, ledgers)

			if tc.checkErr == nil {
				if err != nil {
					t.Fatalf("ExtendStatementTTL returned unexpected error: %v", err)
				}
			} else {
				if err == nil {
					t.Fatal("ExtendStatementTTL returned nil error, want one")
				}
				tc.checkErr(t, err)
			}
			if hash != tc.wantHash {
				t.Errorf("hash = %q, want %q", hash, tc.wantHash)
			}

			sent := recorder.sentEnvelopes()
			if len(sent) != tc.wantSent {
				t.Fatalf("sendTransaction called %d times, want %d", len(sent), tc.wantSent)
			}
			for _, envelopeB64 := range sent {
				assertExtendTTLInvocation(t, envelopeB64, registryOperator, seq, ledgers)
			}
		})
	}
}

// assertExtendTTLInvocation decodes a submitted envelope and checks it is
// a single extend_statement_ttl(operator, seq, ledgers) call against the
// registry — §4's signature, in that order and with those types.
func assertExtendTTLInvocation(t *testing.T, envelopeB64, wantOperator string, wantSeq uint64, wantLedgers uint32) {
	t.Helper()

	var env xdr.TransactionEnvelope
	if err := xdr.SafeUnmarshalBase64(envelopeB64, &env); err != nil {
		t.Fatalf("decode submitted envelope: %v", err)
	}
	ops := env.Operations()
	if len(ops) != 1 {
		t.Fatalf("submitted envelope has %d operations, want 1", len(ops))
	}
	invoke := ops[0].Body.InvokeHostFunctionOp
	if invoke == nil || invoke.HostFunction.InvokeContract == nil {
		t.Fatal("submitted operation is not an InvokeContract host function")
	}
	call := invoke.HostFunction.InvokeContract

	contractID, err := call.ContractAddress.String()
	if err != nil {
		t.Fatalf("encode invoked contract address: %v", err)
	}
	if contractID != realRegistryContractID {
		t.Errorf("invoked contract = %s, want %s", contractID, realRegistryContractID)
	}
	if string(call.FunctionName) != "extend_statement_ttl" {
		t.Errorf("invoked function = %q, want extend_statement_ttl", call.FunctionName)
	}
	if len(call.Args) != 3 {
		t.Fatalf("extend_statement_ttl got %d args, want 3 (operator, seq, ledgers)", len(call.Args))
	}

	gotOperator, err := DecodeAddress(call.Args[0])
	if err != nil {
		t.Fatalf("decode operator arg: %v", err)
	}
	if gotOperator != wantOperator {
		t.Errorf("operator arg = %s, want %s", gotOperator, wantOperator)
	}
	gotSeq, err := DecodeU64(call.Args[1])
	if err != nil {
		t.Fatalf("decode seq arg: %v", err)
	}
	if gotSeq != wantSeq {
		t.Errorf("seq arg = %d, want %d", gotSeq, wantSeq)
	}
	gotLedgers, err := DecodeU32(call.Args[2])
	if err != nil {
		t.Fatalf("decode ledgers arg: %v", err)
	}
	if gotLedgers != wantLedgers {
		t.Errorf("ledgers arg = %d, want %d", gotLedgers, wantLedgers)
	}
}
