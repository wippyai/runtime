// SPDX-License-Identifier: MPL-2.0

package json

import (
	"encoding/json"
	"math"
	"testing"

	lua "github.com/wippyai/go-lua"
)

func TestDecodeNumberRepresentation(t *testing.T) {
	tests := []struct {
		check func(t *testing.T, value lua.LValue)
		name  string
		input string
	}{
		{
			name:  "maximum integer",
			input: "9223372036854775807",
			check: func(t *testing.T, value lua.LValue) {
				t.Helper()
				if value != lua.LInteger(math.MaxInt64) {
					t.Fatalf("got %v (%T), want maximum LInteger", value, value)
				}
			},
		},
		{
			name:  "minimum integer",
			input: "-9223372036854775808",
			check: func(t *testing.T, value lua.LValue) {
				t.Helper()
				if value != lua.LInteger(math.MinInt64) {
					t.Fatalf("got %v (%T), want minimum LInteger", value, value)
				}
			},
		},
		{
			name:  "integer beyond int64",
			input: "9223372036854775808",
			check: func(t *testing.T, value lua.LValue) {
				t.Helper()
				if _, ok := value.(lua.LNumber); !ok {
					t.Fatalf("got %v (%T), want LNumber fallback", value, value)
				}
			},
		},
		{
			name:  "fraction",
			input: "1.25",
			check: func(t *testing.T, value lua.LValue) {
				t.Helper()
				if value != lua.LNumber(1.25) {
					t.Fatalf("got %v (%T), want LNumber(1.25)", value, value)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, err := Decode([]byte(tt.input))
			if err != nil {
				t.Fatalf("Decode(%q): %v", tt.input, err)
			}
			tt.check(t, value)
		})
	}
}

func TestDecodeRejectsUnrepresentableNumber(t *testing.T) {
	if _, err := Decode([]byte("1e400")); err == nil {
		t.Fatal("expected an error for a number outside float64 range")
	}
}

func TestDecodeOneDocument(t *testing.T) {
	for name, decode := range map[string]func([]byte) (lua.LValue, error){"ordinary": Decode, "preserve nulls": DecodeWithNulls} {
		t.Run(name, func(t *testing.T) {
			for _, input := range []string{"{} []", "null false", "1 garbage", "true ]", "[] 1e", "{}\v", "[]\u00a0"} {
				if _, err := decode([]byte(input)); err == nil {
					t.Errorf("accepted %q", input)
				}
			}
			if _, err := decode([]byte("null \t\r\n")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNestedFloatInt64Boundary(t *testing.T) {
	for _, input := range []string{"[9223372036854775808]", "[9223372036854775808.0]", "[-9223372036854775808.0]"} {
		v, err := Decode([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		b, err := Encode(v)
		if err != nil {
			t.Fatal(err)
		}
		var round []float64
		if err := json.Unmarshal(b, &round); err != nil {
			t.Fatal(err)
		}
		if len(round) != 1 || round[0] != float64(v.(*lua.LTable).RawGetInt(1).(lua.LNumber)) {
			t.Errorf("%s became %s", input, b)
		}
	}
}

func TestDecodedStringsSurviveInputReuse(t *testing.T) {
	for name, decode := range map[string]func([]byte) (lua.LValue, error){"plain": Decode, "with nulls": DecodeWithNulls} {
		t.Run(name, func(t *testing.T) {
			input := []byte(`{"plain-key":"ordinary text","escaped\u002dkey":"escaped\u0020text"}`)
			v, err := decode(input)
			if err != nil {
				t.Fatal(err)
			}
			clear(input)
			tbl := v.(*lua.LTable)
			if tbl.RawGetString("plain-key") != lua.LString("ordinary text") || tbl.RawGetString("escaped-key") != lua.LString("escaped text") {
				t.Fatal("decoded keys or values changed when the caller reused its input")
			}
		})
	}
}
