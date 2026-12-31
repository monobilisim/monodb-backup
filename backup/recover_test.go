package backup

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPickDump(t *testing.T) {
	at := func(hour int) time.Time { return time.Date(2026, 12, 29, hour, 0, 0, 0, time.UTC) }
	files := []archivedFile{
		{"2026/12/shop-2026-12-29-010000.sql.gz", at(1)},
		{"Daily/Tue/shop-Tue.sql.7z", at(3)},
		{"Hourly/Tue/Tue-05/shop-Tue-05.sql.gz", at(5)},
		{"2026/12/shop-old-2026-12-29-060000.sql.gz", at(6)}, // another database
		{"2026/12/shop/shop_orders-2026-12-29-060000.sql.gz", at(6)},
		{"Binlog/shop-Tue.sql.gz", at(6)},
		{"2026/12/shop-2026-12-29-090000.sql.gz", at(9)},
	}
	for hour, want := range map[int]string{1: "", 2: files[0].key, 4: files[1].key, 8: files[2].key, 10: files[6].key} {
		got, ok := pickDump(files, "shop", at(hour))
		if got.key != want || ok != (want != "") {
			t.Errorf("before %d:00: got %q, want %q", hour, got.key, want)
		}
	}
}

func TestLogRange(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 12, 29, 10, minute, 0, 0, time.UTC) }
	l := func(name string, minute int) archivedLog { return archivedLog{name: name, created: at(minute)} }
	logs := []archivedLog{l("bin.000001", 0), l("bin.000002", 10), l("bin.000001", 20), l("bin.000002", 30), l("bin.000004", 40)}

	for _, tc := range []struct {
		name     string
		first    string
		dumped   time.Time
		stop     stopPoint
		from, to int
		wantErr  bool
	}{
		{"by position", "bin.000001", at(5), stopPoint{log: 1, pos: 99}, 0, 1, false},
		{"reused name means the log of that time", "bin.000001", at(25), stopPoint{log: 3, pos: 99}, 2, 3, false},
		{"by time", "bin.000001", at(25), stopPoint{until: at(35)}, 2, 3, false},
		{"numbering started over in between", "bin.000001", at(5), stopPoint{log: 3, pos: 99}, 0, 0, true},
		{"a log is missing", "bin.000001", at(25), stopPoint{until: at(45)}, 0, 0, true},
		{"the first log is missing", "bin.000003", at(35), stopPoint{until: at(45)}, 0, 0, true},
		{"dump is newer", "bin.000002", at(35), stopPoint{log: 1, pos: 99}, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			from, to, err := logRange(logs, tc.first, tc.dumped, tc.stop)
			if (err != nil) != tc.wantErr || from != tc.from || to != tc.to {
				t.Fatalf("got %d, %d, %v", from, to, err)
			}
		})
	}
}

// MySQL 5.5 and 5.6 without GTIDs: nothing marks the start of a transaction.
func TestParseUnmarkedBinlog(t *testing.T) {
	event := func(at, end, kind, text string) string {
		return "# at " + at + "\n#261229 10:00:00 server id 1  end_log_pos " + end + " \t" + kind + "\n" + text
	}
	query := "Query\tthread_id=9\texec_time=0\terror_code=0"
	in := event("4", "107", "Start: binlog v 4, server v 5.5.62-log created 261229 10:00:00 at startup", "ROLLBACK/*!*/;\n") +
		event("107", "175", query, "SET TIMESTAMP=1/*!*/;\nSET @@session.sql_mode=0/*!*/;\nBEGIN\n/*!*/;\n") +
		event("175", "220", "Table_map: `shop`.`orders` mapped to number 33", "") +
		event("220", "260", "Delete_rows: table id 33 flags: STMT_END_F", "### DELETE FROM shop.orders\n### DELETE FROM `shop`.`orders`\n### WHERE\n###   @1=1\n") +
		event("260", "287", "Xid = 12", "COMMIT/*!*/;\n") +
		event("287", "315", "User_var", "SET @`x`:=1/*!*/;\n") +
		event("315", "400", query, "use `shop`/*!*/;\nSET TIMESTAMP=1/*!*/;\nALTER TABLE orders\nDROP COLUMN x\n/*!*/;\n") +
		event("400", "470", query, "SET TIMESTAMP=1/*!*/;\nSET PASSWORD FOR 'a'@'%'='*0'\n/*!*/;\n") +
		event("470", "540", query, "SET TIMESTAMP=1/*!*/;\nBEGIN\n/*!*/;\n") +
		event("540", "568", "Intvar", "SET INSERT_ID=5/*!*/;\n") +
		event("568", "700", query, "SET TIMESTAMP=1/*!*/;\nINSERT INTO log VALUES ('a\nCOMMIT\nb')\n/*!*/;\n") +
		event("700", "770", query, "SET TIMESTAMP=1/*!*/;\nCOMMIT\n/*!*/;\n") +
		event("770", "840", query, "SET TIMESTAMP=1/*!*/;\nTRUNCATE orders\n/*!*/;\n")
	type short struct {
		start, end int64
		ddl        bool
		deleted    int
		statement  string
	}
	var got []short
	if _, err := parseBinlog(strings.NewReader(in), func(tx transaction) bool {
		got = append(got, short{tx.start, tx.end, tx.ddl, tx.deleted("shop", "orders"), tx.statement})
		return true
	}); err != nil {
		t.Fatal(err)
	}
	want := []short{{107, 287, false, 1, ""}, {287, 400, true, 0, "ALTER TABLE orders DROP COLUMN x"}, {400, 470, false, 0, ""}, {470, 770, false, 0, ""}, {770, 840, true, 0, "TRUNCATE orders"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestParseBinlog(t *testing.T) {
	in := "# at 4\n#261229 10:00:00 server id 1  end_log_pos 256 CRC32 0x1a2b3c4d \tStart: binlog v 4\n" +
		"# at 400\n#261229  9:05:07 server id 1  end_log_pos 442 CRC32 0x1a2b3c4d \tGTID 1-1-7 trans\n/*M!100001 SET @@session.gtid_seq_no=7*//*!*/;\n" +
		"# at 442\n#261229  9:05:07 server id 1  end_log_pos 500 CRC32 0x1a2b3c4d \tAnnotate_rows:\n#Q> DELETE FROM orders\n#Q> WHERE 1\n" +
		"### DELETE FROM `shop`.`orders`\n### WHERE\n###   @1='### DELETE FROM `shop`.`fake`'\n### DELETE FROM `shop`.`orders`\n### UPDATE `other`.`a``b`\n" +
		"### WHERE\n###   @1='" + strings.Repeat("x", 200<<10) + "'\n" +
		"# at 600\n#261229  9:05:07 server id 1  end_log_pos 631 CRC32 0x1a2b3c4d \tXid = 12\nCOMMIT/*!*/;\n" +
		"# at 631\n#261229 10:00:01 server id 1  end_log_pos 673 CRC32 0x1a2b3c4d \tGTID 1-1-8 ddl thread_id=42\n/*M!100001 SET @@session.gtid_seq_no=8*//*!*/;\n" +
		"# at 673\n#261229 10:00:01 server id 1  end_log_pos 760 CRC32 0x1a2b3c4d \tQuery\tthread_id=9\texec_time=0\nuse `shop`/*!*/;\nSET TIMESTAMP=1/*!*/;\nTRUNCATE TABLE orders\n/*!*/;\n" +
		"# at 760\n#261229 10:00:02 server id 1  end_log_pos 807 CRC32 0x1a2b3c4d \tRotate to bin.000002  pos: 4\n"
	var got []transaction
	if _, err := parseBinlog(strings.NewReader(in), func(tx transaction) bool { got = append(got, tx); return true }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d transactions, want 2: %+v", len(got), got)
	}
	del, ddl := got[0], got[1]
	if del.gtid != "1-1-7" || del.start != 400 || del.end != 631 || del.time.Hour() != 9 || del.statement != "DELETE FROM orders WHERE 1" {
		t.Errorf("DELETE read as %+v", del)
	}
	if want := map[string]tableChange{"shop.orders": {deletes: 2, columns: 0}, "other.a`b": {updates: 1}}; !reflect.DeepEqual(del.changes, want) {
		t.Errorf("changes = %v, want %v", del.changes, want)
	}
	if ddl.statement != "TRUNCATE TABLE orders" || !ddl.drops("shop", "orders") || ddl.drops("other", "") || ddl.end != 760 {
		t.Errorf("TRUNCATE read as %+v", ddl)
	}
}

func TestParseMySQLBinlog(t *testing.T) {
	in := "# at 235\n#261229 10:00:00 server id 1  end_log_pos 314 CRC32 0x1a2b3c4d \tAnonymous_GTID\tlast_committed=0\tsequence_number=1\trbr_only=yes\n" +
		"# original_commit_timestamp=1\n/*!80014 SET @@session.original_server_version=80408*//*!*/;\nSET @@SESSION.GTID_NEXT= 'ANONYMOUS'/*!*/;\n" +
		"# at 314\n#261229 10:00:00 server id 1  end_log_pos 390 CRC32 0x1a2b3c4d \tQuery\tthread_id=9\texec_time=0\nSET TIMESTAMP=1/*!*/;\nBEGIN\n/*!*/;\n" +
		"# at 390\n#261229 10:00:00 server id 1  end_log_pos 450 CRC32 0x1a2b3c4d \tRows_query\n# DELETE FROM orders\n# WHERE 1\n" +
		"# at 450\n#261229 10:00:00 server id 1  end_log_pos 500 CRC32 0x1a2b3c4d \tDelete_rows: table id 90 flags: STMT_END_F\n" +
		"### DELETE FROM `shop`.`orders`\n### WHERE\n###   @1=1 /* INT */\n###   @2='a' /* STRING */\n### DELETE FROM `shop`.`orders`\n### WHERE\n###   @1=2 /* INT */\n" +
		"# at 500\n#261229 10:00:00 server id 1  end_log_pos 531 CRC32 0x1a2b3c4d \tXid = 12\nCOMMIT/*!*/;\n" +
		"# at 531\n#261229 10:00:01 server id 1  end_log_pos 608 CRC32 0x1a2b3c4d \tGTID\tlast_committed=1\tsequence_number=2\trbr_only=no\n" +
		"SET @@SESSION.GTID_NEXT= '3e11fa47-71ca-11e1-9e33-c80aa9429562:23'/*!*/;\n" +
		"# at 608\n#261229 10:00:01 server id 1  end_log_pos 700 CRC32 0x1a2b3c4d \tQuery\tthread_id=9\texec_time=0\nuse `shop`/*!*/;\nSET TIMESTAMP=1/*!*/;\nDROP TABLE `orders` /* generated by server */\n/*!*/;\n"
	var got []transaction
	if _, err := parseBinlog(strings.NewReader(in), func(tx transaction) bool { got = append(got, tx); return true }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d transactions, want 2: %+v", len(got), got)
	}
	del, ddl := got[0], got[1]
	if del.gtid != anonymous || del.ddl || del.start != 235 || del.end != 531 || del.statement != "DELETE FROM orders WHERE 1" ||
		del.changes["shop.orders"] != (tableChange{deletes: 2, columns: 1}) {
		t.Errorf("DELETE read as %+v", del)
	}
	if ddl.gtid != "3e11fa47-71ca-11e1-9e33-c80aa9429562:23" || !ddl.drops("shop", "orders") {
		t.Errorf("DROP read as %+v", ddl)
	}
}

func TestPositionFinder(t *testing.T) {
	var p positionFinder
	for _, part := range []string{"-- MariaDB dump\n-- CHANGE MASTER TO MASTER_LOG_FILE='bin.000003', MASTER_LOG_POS=12", "345;\nCREATE TABLE"} {
		if _, err := p.Write([]byte(part)); err != nil {
			t.Fatal(err)
		}
	}
	if want := (binlogPosition{"bin.000003", 12345}); p.found != want {
		t.Fatalf("got %v, want %v", p.found, want)
	}
	if _, err := new(positionFinder).Write(make([]byte, 100<<10)); !errors.Is(err, errNoPosition) {
		t.Fatalf("a dump without position gave %v", err)
	}
}

func TestTableFilter(t *testing.T) {
	section := func(table, rows string) string {
		return "--\n-- Dumping data for table `" + table + "`\n--\n\nLOCK TABLES `" + table + "` WRITE;\n" + rows + "SET AUTOCOMMIT=@OLD_AUTOCOMMIT;\n"
	}
	structure := func(table string) string {
		return "--\n-- Table structure for table `" + table + "`\n--\n\nCREATE TABLE `" + table + "` (id int);\n"
	}
	// Long lines, and rows that look like the end of the data.
	big := "INSERT INTO `x` VALUES (1,'" + strings.Repeat("UNLOCK TABLES;", 200) + "'),\n(2,'-- Table structure for table `x`');\n"
	routine := "\n--\n-- Dumping routines for database 'shop'\n--\nCREATE PROCEDURE p()\nBEGIN\nINSERT INTO `skip` VALUES (1);\nEND ;;\n"
	in := structure("skip") + section("skip", big) + structure("we``ird") + section("we``ird", big) + structure("z") + section("z", big) + routine
	want := structure("skip") + section("skip", "") + structure("we``ird") + section("we``ird", big) + structure("z") + section("z", "") + routine
	for _, size := range []int{1, 7, 100, 511, 4096, len(in)} {
		var out strings.Builder
		f := &tableFilter{w: &out, keep: func(name string) bool { return name == "we`ird" }}
		for rest := in; rest != ""; {
			n := min(size, len(rest))
			if written, err := f.Write([]byte(rest[:n])); err != nil || written != n {
				t.Fatal(written, err)
			}
			rest = rest[n:]
		}
		if out.String() != want {
			t.Fatalf("in parts of %d bytes got:\n%.2000s\nwant:\n%.2000s", size, out.String(), want)
		}
	}
}

func TestCircular(t *testing.T) {
	got := circular([]string{"cats", "dept", "emp", "items", "orders"}, []string{"cats/cats", "dept/emp", "emp/dept", "items/orders", "orders/dept"})
	if want := []string{"cats", "dept", "emp"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParentsFirst(t *testing.T) {
	got := parentsFirst([]string{"a_notes", "items", "orders"}, []string{"a_notes/items", "items/orders", "orders/orders", "x/orders"})
	if want := []string{"orders", "items", "a_notes"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
