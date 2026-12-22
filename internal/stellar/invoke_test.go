package stellar

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"log"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// TestAuthorizeInvocation_MalformedContractID asserts that a malformed contract
// ID results in an error rather than a panic, satisfying CLAUDE.md §8 ("No
// panics outside main startup validation. A library function returns an error").
func TestAuthorizeInvocation_MalformedContractID(t *testing.T) {
	kp, err := keypair.Random()
	if err != nil {
		t.Fatalf("keypair.Random: %v", err)
	}

	tests := []struct {
		name       string
		contractID string
	}{
		{"empty string", ""},
		{"not base32", "NOTACONTRACTID!!!"},
		{"bad checksum", "CAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAB"},
		{"too short", "CAAA"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := AuthorizeInvocation("Test SDF Network ; September 2015", kp, tt.contractID, "fn", []xdr.ScVal{}, 100)
			if err == nil {
				t.Fatalf("AuthorizeInvocation(%q) returned nil error, want error for malformed contract ID", tt.contractID)
			}
			if !strings.Contains(err.Error(), "stellar:") {
				t.Errorf("error %q does not carry expected stellar: prefix", err.Error())
			}
		})
	}
}

// sameScVal compares two ScVals by their XDR encoding. ScVal holds pointers
// per union arm, so `==` compares pointer identity and a round-tripped value
// never matches the one it was built from.
func sameScVal(t *testing.T, a, b xdr.ScVal) bool {
	t.Helper()
	aRaw, err := a.MarshalBinary()
	if err != nil {
		t.Fatalf("marshal left ScVal: %v", err)
	}
	bRaw, err := b.MarshalBinary()
	if err != nil {
		t.Fatalf("marshal right ScVal: %v", err)
	}
	return bytes.Equal(aRaw, bRaw)
}

// metaB64 marshals a TransactionMeta to the base64 form decodeReturnValue
// takes, so each case states the meta it is testing rather than a blob.
func metaB64(t *testing.T, meta xdr.TransactionMeta) string {
	t.Helper()
	raw, err := meta.MarshalBinary()
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// TestDecodeReturnValue covers every branch of decodeReturnValue (#470): the
// two meta versions that carry a Soroban return value, and each way the meta
// can fail to carry one.
//
// The function's doc comment explains why both V3 and V4 are handled — the
// field moved across a protocol upgrade and either can be live depending on
// the network's protocol version — so both are asserted to return the value,
// not merely to avoid an error.
func TestDecodeReturnValue(t *testing.T) {
	want := ScvU32(42)
	v4Value := want

	tests := []struct {
		name    string
		meta    string
		want    *xdr.ScVal
		wantErr string
	}{
		{
			name: "v3 soroban meta carries the return value",
			meta: metaB64(t, xdr.TransactionMeta{
				V: 3,
				V3: &xdr.TransactionMetaV3{
					SorobanMeta: &xdr.SorobanTransactionMeta{ReturnValue: want},
				},
			}),
			want: &want,
		},
		{
			name: "v4 soroban meta carries the return value",
			meta: metaB64(t, xdr.TransactionMeta{
				V: 4,
				V4: &xdr.TransactionMetaV4{
					SorobanMeta: &xdr.SorobanTransactionMetaV2{ReturnValue: &v4Value},
				},
			}),
			want: &v4Value,
		},
		{
			name:    "not base64",
			meta:    "not base64!!",
			wantErr: "decode result meta",
		},
		{
			name:    "valid base64 that is not transaction meta",
			meta:    base64.StdEncoding.EncodeToString([]byte{0xff, 0xff, 0xff, 0xff}),
			wantErr: "unmarshal result meta",
		},
		{
			// V3 present but no Soroban meta: a classic (non-Soroban)
			// transaction, which has no return value to extract.
			name:    "v3 without soroban meta",
			meta:    metaB64(t, xdr.TransactionMeta{V: 3, V3: &xdr.TransactionMetaV3{}}),
			wantErr: "carries no Soroban return value",
		},
		{
			name:    "v4 without soroban meta",
			meta:    metaB64(t, xdr.TransactionMeta{V: 4, V4: &xdr.TransactionMetaV4{}}),
			wantErr: "carries no Soroban return value",
		},
		{
			// V4 Soroban meta whose ReturnValue pointer is nil — distinct
			// from "no Soroban meta", and the reason the V4 arm tests the
			// pointer rather than only the meta.
			name: "v4 soroban meta with a nil return value",
			meta: metaB64(t, xdr.TransactionMeta{
				V:  4,
				V4: &xdr.TransactionMetaV4{SorobanMeta: &xdr.SorobanTransactionMetaV2{}},
			}),
			wantErr: "carries no Soroban return value",
		},
		{
			// An older meta version the switch has no arm for at all.
			name:    "v2 meta",
			meta:    metaB64(t, xdr.TransactionMeta{V: 2, V2: &xdr.TransactionMetaV2{}}),
			wantErr: "carries no Soroban return value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := decodeReturnValue(tt.meta)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("decodeReturnValue(%q) = %v, want error %q", tt.name, got, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %q, want it to contain %q", err, tt.wantErr)
				}
				// Every error the function returns is prefixed, so a caller
				// can tell a decode failure from an RPC one.
				if !strings.HasPrefix(err.Error(), "stellar: ") {
					t.Errorf("error = %q, want the stellar: prefix", err)
				}
				if got != (xdr.ScVal{}) {
					t.Errorf("value = %v on error, want the zero ScVal", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeReturnValue: %v", err)
			}
			// Compared by encoding, not by struct equality: ScVal holds
			// pointers, so a value that survived a marshal round trip is
			// never `==` to the one that went in.
			if !sameScVal(t, got, *tt.want) {
				t.Errorf("value = %v, want %v", got, *tt.want)
			}
		})
	}
}

// TestDecodeReturnValue_ReportsTheMetaVersion asserts the failure names the
// version it saw. Without it, "carries no Soroban return value" gives an
// operator nothing to act on; with it, they know which protocol shape arrived.
func TestDecodeReturnValue_ReportsTheMetaVersion(t *testing.T) {
	_, err := decodeReturnValue(metaB64(t, xdr.TransactionMeta{V: 2, V2: &xdr.TransactionMetaV2{}}))
	if err == nil {
		t.Fatal("decodeReturnValue(v2) = nil error, want one")
	}
	if !strings.Contains(err.Error(), "version 2") {
		t.Errorf("error = %q, want it to name version 2", err)
	}
}

// TestAuthCredentialsAddressKey covers every branch of
// authCredentialsAddressKey (#472).
//
// The function keys an auth entry by the address it authorizes, so
// mergeAuthEntries can tell a caller-supplied entry from the recorded one it
// supersedes. Its contract is "a comparable key, or false": every branch that
// cannot produce one must return false rather than an empty-but-true key,
// because an empty key would collide with every other entry that failed the
// same way.
func TestAuthCredentialsAddressKey(t *testing.T) {
	kp, err := keypair.Random()
	if err != nil {
		t.Fatalf("keypair.Random: %v", err)
	}
	accountAddr := xdr.MustAddress(kp.Address())
	scAddr := xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeAccount, AccountId: &accountAddr}

	contractID := xdr.Hash{1, 2, 3}
	contractAddr := xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: (*xdr.ContractId)(&contractID)}

	wantAccountKey, err := scAddr.MarshalBinary()
	if err != nil {
		t.Fatalf("marshal account address: %v", err)
	}
	wantContractKey, err := contractAddr.MarshalBinary()
	if err != nil {
		t.Fatalf("marshal contract address: %v", err)
	}

	tests := []struct {
		name    string
		creds   xdr.SorobanCredentials
		wantKey string
		wantOK  bool
	}{
		{
			name: "address credentials key by their account address",
			creds: xdr.SorobanCredentials{
				Type:    xdr.SorobanCredentialsTypeSorobanCredentialsAddress,
				Address: &xdr.SorobanAddressCredentials{Address: scAddr},
			},
			wantKey: string(wantAccountKey),
			wantOK:  true,
		},
		{
			name: "address credentials key by their contract address",
			creds: xdr.SorobanCredentials{
				Type:    xdr.SorobanCredentialsTypeSorobanCredentialsAddress,
				Address: &xdr.SorobanAddressCredentials{Address: contractAddr},
			},
			wantKey: string(wantContractKey),
			wantOK:  true,
		},
		{
			name: "addressV2 credentials key by their address",
			creds: xdr.SorobanCredentials{
				Type:      xdr.SorobanCredentialsTypeSorobanCredentialsAddressV2,
				AddressV2: &xdr.SorobanAddressCredentials{Address: scAddr},
			},
			wantKey: string(wantAccountKey),
			wantOK:  true,
		},
		{
			// The doc comment's stated exclusion: a source-account credential
			// has no address of its own to key by.
			name:   "source account has no address to key by",
			creds:  xdr.SorobanCredentials{Type: xdr.SorobanCredentialsTypeSorobanCredentialsSourceAccount},
			wantOK: false,
		},
		{
			// Type says Address but the union arm is nil — a malformed entry
			// from the network, which must not key as the empty string.
			name:   "address type with a nil address arm",
			creds:  xdr.SorobanCredentials{Type: xdr.SorobanCredentialsTypeSorobanCredentialsAddress},
			wantOK: false,
		},
		{
			name:   "addressV2 type with a nil addressV2 arm",
			creds:  xdr.SorobanCredentials{Type: xdr.SorobanCredentialsTypeSorobanCredentialsAddressV2},
			wantOK: false,
		},
		{
			name:   "an unknown credentials type",
			creds:  xdr.SorobanCredentials{Type: xdr.SorobanCredentialsType(99)},
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, ok := authCredentialsAddressKey(tt.creds)
			if ok != tt.wantOK {
				t.Fatalf("ok = %t, want %t", ok, tt.wantOK)
			}
			if !tt.wantOK {
				if key != "" {
					t.Errorf("key = %q, want empty when not ok", key)
				}
				return
			}
			if key != tt.wantKey {
				t.Errorf("key = %x, want %x", key, tt.wantKey)
			}
		})
	}
}

// TestAuthCredentialsAddressKey_DistinguishesAddresses is the property
// mergeAuthEntries actually depends on: two different addresses must not share
// a key, or a caller's entry would supersede an unrelated recorded one.
func TestAuthCredentialsAddressKey_DistinguishesAddresses(t *testing.T) {
	first, err := keypair.Random()
	if err != nil {
		t.Fatalf("keypair.Random: %v", err)
	}
	second, err := keypair.Random()
	if err != nil {
		t.Fatalf("keypair.Random: %v", err)
	}
	credsFor := func(address string) xdr.SorobanCredentials {
		t.Helper()
		accountID := xdr.MustAddress(address)
		return xdr.SorobanCredentials{
			Type: xdr.SorobanCredentialsTypeSorobanCredentialsAddress,
			Address: &xdr.SorobanAddressCredentials{Address: xdr.ScAddress{
				Type:      xdr.ScAddressTypeScAddressTypeAccount,
				AccountId: &accountID,
			}},
		}
	}

	firstKey, ok := authCredentialsAddressKey(credsFor(first.Address()))
	if !ok {
		t.Fatal("first address did not key")
	}
	secondKey, ok := authCredentialsAddressKey(credsFor(second.Address()))
	if !ok {
		t.Fatal("second address did not key")
	}
	if firstKey == secondKey {
		t.Error("two different addresses produced the same key")
	}

	// And an Address and an AddressV2 credential for the *same* address must
	// key identically, which is what lets a V2 entry supersede a V1 one.
	accountID := xdr.MustAddress(first.Address())
	v2Key, ok := authCredentialsAddressKey(xdr.SorobanCredentials{
		Type: xdr.SorobanCredentialsTypeSorobanCredentialsAddressV2,
		AddressV2: &xdr.SorobanAddressCredentials{Address: xdr.ScAddress{
			Type:      xdr.ScAddressTypeScAddressTypeAccount,
			AccountId: &accountID,
		}},
	})
	if !ok {
		t.Fatal("addressV2 did not key")
	}
	if v2Key != firstKey {
		t.Error("Address and AddressV2 for the same address produced different keys")
	}
}

// ExampleSimulateCall reads an operator's latest price book version through
// the generic call underneath the typed bindings. The source account is
// arbitrary because a simulated read never touches its state. It replays the
// recorded latest fixture. No // Output: is asserted, deliberately: go test
// then only compiles this example, which is enough to break the build if the
// signature changes, while TestPriceBook_Latest asserts the value this call
// returns.
func ExampleSimulateCall() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	handler, err := sequencedFixtureHandler(map[string][]string{
		"simulateTransaction": {"pricebook_latest"},
	})
	if err != nil {
		log.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	operator, err := ScvAddress(realOperator)
	if err != nil {
		log.Fatal(err)
	}
	result, err := SimulateCall(ctx, NewClient(srv.URL, nil), readOnlySourceAccount, realPriceBookContractID, "latest", []xdr.ScVal{operator})
	if err != nil {
		log.Fatal(err)
	}
	version, err := DecodeU32(result)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("latest version:", version)
}

// ExampleInvokeAndSubmit performs a single-party contract write: price_book's
// publish, where the signer is both the transaction source and the operator
// whose authorization the contract requires. A call that also needs a second
// party's authorization, such as resolve_dispute, uses
// InvokeAndSubmitWithAuth instead. The returned value is decoded from the
// settled transaction's own result metadata, not from what simulation
// predicted, so it is the value that actually landed on chain. It replays
// the recorded responses of a real testnet publish (account lookup,
// simulate, send, poll), so no real network connection is opened. No
// // Output: is asserted, deliberately: go test then only compiles this
// example, which is enough to break the build if the signature changes,
// while TestPriceBook_Publish asserts the same flow's version and
// transaction hash.
func ExampleInvokeAndSubmit() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	handler, err := sequencedFixtureHandler(map[string][]string{
		"getLedgerEntries":    {"pricebook_publish_01_getledgerentries_account"},
		"simulateTransaction": {"pricebook_publish_02_simulate"},
		"sendTransaction":     {"pricebook_publish_03_send"},
		"getTransaction":      {"pricebook_publish_04_gettransaction_success"},
	})
	if err != nil {
		log.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// The same disposable testnet signer TestPriceBook_Publish uses.
	signer, err := keypair.ParseFull("SBE7WEPVPEWTUGU2BV5UKXMATWS5P47HZQQ3VPCVCHMXK37UMS63DUFU")
	if err != nil {
		log.Fatal(err)
	}
	operator, err := ScvAddress(signer.Address())
	if err != nil {
		log.Fatal(err)
	}
	scheduleHash := sha256.Sum256([]byte("example price schedule"))
	args := []xdr.ScVal{
		operator,
		ScvBytes(scheduleHash[:]),
		ScvString("https://example.com/schedule.json"),
		ScvU32(4750000),
	}

	result, tx, err := InvokeAndSubmit(ctx, NewClient(srv.URL, nil), "Test SDF Network ; September 2015", signer, realPriceBookContractID, "publish", args)
	if err != nil {
		// tx is set on every failure after the node answered
		// sendTransaction (refused at submission, failed on chain, or a
		// return value that would not decode), so a caller can log the
		// hash it needs to investigate. It is empty only when nothing was
		// submitted.
		log.Fatal(err)
	}
	version, err := DecodeU32(result)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("published version:", version)
	fmt.Println("transaction:", tx)
}
