package pricebook

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

const (
	secondOperator = "GBRPYHIL2CI3FNQ4BXLFMNDLFJUNPU2HY3ZMFSHONUCEOASW7QC7OX2H"
	thirdOperator  = "GAHK7EEG2WWHVKDNT4CEQFZGKF2LGDSW2IVM4S5DP42RBW3K6BTODB4A"
)

// TestSource_Operators covers operators, the list Run refreshes from. It
// has no error return; what it can get wrong is which operators it
// reports. An operator missing from it is one whose catalog Run silently
// stops refreshing, so the collector keeps pricing against a schedule the
// operator has since replaced.
func TestSource_Operators(t *testing.T) {
	doc := scheduleDoc("1000")

	tests := []struct {
		name string
		// asked are the operators CatalogFor is called for, in order.
		asked []string
		// latestErr, when set, makes every chain read fail.
		latestErr error
		want      []string
	}{
		{
			name: "a source never asked about anyone knows no operators",
			want: []string{},
		},
		{
			name:  "one operator asked about is reported",
			asked: []string{testOperator},
			want:  []string{testOperator},
		},
		{
			name:  "every operator asked about is reported exactly once",
			asked: []string{thirdOperator, testOperator, secondOperator, testOperator, thirdOperator},
			want:  []string{testOperator, secondOperator, thirdOperator},
		},
		{
			// The first CatalogFor for an operator fails when the chain
			// read does, but the operator is still recorded: Run's next
			// tick is what retries it, so dropping it here would mean an
			// operator whose first read failed is never priced at all.
			name:      "an operator whose first load failed is still reported",
			asked:     []string{testOperator, secondOperator},
			latestErr: errors.New("rpc unavailable"),
			want:      []string{testOperator, secondOperator},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			book := newFakeBook(published(1, 1000, doc, "https://example.com/schedule.json"))
			book.latestErr = tt.latestErr
			source, err := NewSource(Config{
				Book:  book,
				Fetch: func(context.Context, string) ([]byte, error) { return doc, nil },
			})
			if err != nil {
				t.Fatalf("NewSource returned unexpected error: %v", err)
			}

			for _, operator := range tt.asked {
				_, err := source.CatalogFor(context.Background(), operator)
				if (err != nil) != (tt.latestErr != nil) {
					t.Fatalf("CatalogFor(%s) error = %v, want error: %v", operator, err, tt.latestErr != nil)
				}
			}

			got := source.operators()
			// The order comes from map iteration and means nothing; sort
			// both sides so only membership and multiplicity are compared.
			slices.Sort(got)
			want := slices.Clone(tt.want)
			slices.Sort(want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("operators() = %v, want %v", got, want)
			}
		})
	}
}

// TestSource_Run_RefreshesEveryOperator pins operators' one caller: each
// Run tick refreshes every operator operators reports, once. It runs in a
// testing/synctest bubble so the TTL-long tick happens on a fake clock
// instead of the test waiting for it.
func TestSource_Run_RefreshesEveryOperator(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		doc := scheduleDoc("1000")
		book := newFakeBook(published(1, 1000, doc, "https://example.com/schedule.json"))
		source, err := NewSource(Config{
			Book:  book,
			Fetch: func(context.Context, string) ([]byte, error) { return doc, nil },
			TTL:   time.Minute,
		})
		if err != nil {
			t.Fatalf("NewSource returned unexpected error: %v", err)
		}

		operators := []string{testOperator, secondOperator, thirdOperator}
		for _, operator := range operators {
			if _, err := source.CatalogFor(context.Background(), operator); err != nil {
				t.Fatalf("CatalogFor(%s) returned unexpected error: %v", operator, err)
			}
		}
		before, _ := book.counts()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			source.Run(ctx)
		}()

		time.Sleep(source.TTL())
		synctest.Wait()
		after, _ := book.counts()
		if got, want := after-before, len(operators); got != want {
			t.Errorf("one Run tick made %d chain reads, want one per operator (%d)", got, want)
		}

		cancel()
		<-done
	})
}
