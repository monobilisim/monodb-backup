package backup

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestPendingBinlogs(t *testing.T) {
	l := func(name string, size int64) binlogFile { return binlogFile{name, size} }
	logs := []binlogFile{l("bin.000004", 40), l("bin.000005", 50), l("bin.000006", 60)}

	for _, tc := range []struct {
		name    string
		last    binlogFile
		want    []binlogFile
		wantErr bool
	}{
		{"first run takes every log", binlogFile{}, logs, false},
		{"continues after the last archived log", l("bin.000005", 50), logs[2:], false},
		{"nothing new", l("bin.000006", 60), nil, false},
		{"last archived log was purged since", l("bin.000003", 30), logs, false},
		{"logs purged before they were archived", l("bin.000001", 10), logs, true},
		{"numbering started over", l("bin.000009", 90), logs, true},
		{"numbering started over and reached the same name", l("bin.000005", 999), logs, true},
		{"log_bin was renamed", l("old.000003", 30), logs, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pendingBinlogs(logs, tc.last)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error: %v", err, tc.wantErr)
			}
			if len(got) != len(tc.want) || (len(got) > 0 && !reflect.DeepEqual(got, tc.want)) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBinlogCreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bin.000001")
	if err := os.WriteFile(path, []byte("\xfebin\x00\x2b\x5b\x6b\x0f"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := binlogCreated(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Unix(0x6b5b2b00, 0); !got.Equal(want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	if err := os.WriteFile(path, []byte("not a binlog"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := binlogCreated(path); err == nil {
		t.Fatal("accepted a file that is not a binary log")
	}
}
