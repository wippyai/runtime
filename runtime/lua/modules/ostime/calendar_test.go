// SPDX-License-Identifier: MPL-2.0

package ostime

import (
	"testing"
	"time"
	_ "time/tzdata"

	lua "github.com/wippyai/go-lua"
)

func TestCalendarWeekBoundaries(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	for _, tc := range []struct{ day, want string }{
		{"2021-01-01", "00 00 2020-53"},
		{"2021-01-03", "01 00 2020-53"},
		{"2021-01-04", "01 01 2021-01"},
		{"2023-01-01", "01 00 2022-52"},
		{"2024-01-01", "00 01 2024-01"},
		{"2024-12-30", "52 53 2025-01"},
		{"2024-12-31", "52 53 2025-01"},
	} {
		day, err := time.Parse("2006-01-02", tc.day)
		if err != nil {
			t.Fatal(err)
		}
		if got := formatDate(l, "%U %W %G-%V", day); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.day, got, tc.want)
		}
	}
}

func TestDateTableDaylightSaving(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	for _, tc := range []struct {
		zone  string
		month time.Month
		want  bool
	}{
		{"Asia/Tokyo", time.July, false},
		{"America/New_York", time.January, false},
		{"America/New_York", time.July, true},
		{"UTC", time.July, false},
	} {
		loc, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		osDateTable(l, time.Date(2024, tc.month, 15, 12, 0, 0, 0, loc))
		got := l.Get(-1).(*lua.LTable).RawGetString("isdst")
		l.Pop(1)
		if got != lua.LBool(tc.want) {
			t.Errorf("%s in %v: got %v, want %v", tc.zone, tc.month, got, tc.want)
		}
	}
}
