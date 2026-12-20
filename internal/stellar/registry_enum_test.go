package stellar

import (
	"errors"
	"strings"
	"testing"

	"github.com/stellar/go-stellar-sdk/xdr"
)

func TestDecodeUnitEnumVariant(t *testing.T) {
	tests := []struct {
		name          string
		in            xdr.ScVal
		want          string
		wantErrorText string
		wantType      *ErrWrongScValType
	}{
		{
			name: "valid unit enum variant",
			in:   ScvVec([]xdr.ScVal{ScvSymbol("MppSession")}),
			want: "MppSession",
		},
		{
			name:     "value is not a vector",
			in:       ScvU32(7),
			wantType: &ErrWrongScValType{Want: xdr.ScValTypeScvVec, Got: xdr.ScValTypeScvU32},
		},
		{
			name:          "empty vector",
			in:            ScvVec(nil),
			wantErrorText: "unit enum vec has 0 items, want 1",
		},
		{
			name:          "vector has multiple items",
			in:            ScvVec([]xdr.ScVal{ScvSymbol("MppSession"), ScvSymbol("X402")}),
			wantErrorText: "unit enum vec has 2 items, want 1",
		},
		{
			name:     "variant is not a symbol",
			in:       ScvVec([]xdr.ScVal{ScvU32(7)}),
			wantType: &ErrWrongScValType{Want: xdr.ScValTypeScvSymbol, Got: xdr.ScValTypeScvU32},
		},
		{
			name:     "symbol has no value",
			in:       ScvVec([]xdr.ScVal{{Type: xdr.ScValTypeScvSymbol}}),
			wantType: &ErrWrongScValType{Want: xdr.ScValTypeScvSymbol, Got: xdr.ScValTypeScvSymbol},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := decodeUnitEnumVariant(tt.in)
			if tt.wantType != nil || tt.wantErrorText != "" {
				if err == nil {
					t.Fatalf("decodeUnitEnumVariant returned %q, want error", got)
				}
				if got != "" {
					t.Errorf("decodeUnitEnumVariant returned %q alongside error %v, want empty result", got, err)
				}
				if tt.wantType != nil {
					var wrongType *ErrWrongScValType
					if !errors.As(err, &wrongType) {
						t.Fatalf("error = %v, want *ErrWrongScValType", err)
					}
					if wrongType.Want != tt.wantType.Want || wrongType.Got != tt.wantType.Got {
						t.Errorf("ErrWrongScValType = {Want:%s Got:%s}, want {Want:%s Got:%s}",
							wrongType.Want, wrongType.Got, tt.wantType.Want, tt.wantType.Got)
					}
				}
				if tt.wantErrorText != "" && !strings.Contains(err.Error(), tt.wantErrorText) {
					t.Errorf("error = %q, want it to contain %q", err, tt.wantErrorText)
				}
				return
			}

			if err != nil {
				t.Fatalf("decodeUnitEnumVariant returned unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("decodeUnitEnumVariant = %q, want %q", got, tt.want)
			}
		})
	}
}
