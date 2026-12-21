package valcmp

import (
	"errors"
	"fmt"
	"testing"

	"ghala.dev/internal/jsonb"
	"ghala.dev/internal/record"
)

func TestMapJSONBErrMatchesRecordContract(t *testing.T) {
	if got := mapJSONBErr(nil); got != nil {
		t.Fatalf("mapJSONBErr(nil) = %v, want nil", got)
	}

	cases := []struct {
		name      string
		in        error
		want      []error
		forbidAll []error
	}{
		{
			name:      "var_length_too_large",
			in:        fmt.Errorf("%w: %w", jsonb.ErrInvalidJSONB, jsonb.ErrVarLengthTooLarge),
			want:      []error{record.ErrValueTooLarge},
			forbidAll: []error{jsonb.ErrInvalidJSONB, jsonb.ErrVarLengthTooLarge},
		},
		{
			name:      "invalid_utf8",
			in:        fmt.Errorf("%w: %w", jsonb.ErrInvalidJSONB, jsonb.ErrInvalidUTF8),
			want:      []error{record.ErrInvalidJSONB, record.ErrInvalidUTF8},
			forbidAll: []error{jsonb.ErrInvalidJSONB},
		},
		{
			name:      "invalid_jsonb",
			in:        jsonb.ErrInvalidJSONB,
			want:      []error{record.ErrInvalidJSONB},
			forbidAll: []error{jsonb.ErrInvalidJSONB},
		},
		{
			name:      "buffer_too_small",
			in:        jsonb.ErrBufferTooSmall,
			want:      []error{record.ErrInvalidJSONB},
			forbidAll: []error{jsonb.ErrBufferTooSmall, jsonb.ErrInvalidJSONB},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mapJSONBErr(tc.in)
			for _, w := range tc.want {
				if !errors.Is(got, w) {
					t.Fatalf("mapJSONBErr(%v) = %v, want errors.Is(%v)", tc.in, got, w)
				}
			}
			for _, f := range tc.forbidAll {
				if errors.Is(got, f) {
					t.Fatalf("mapJSONBErr(%v) = %v, must not leak %v", tc.in, got, f)
				}
			}
		})
	}
}
