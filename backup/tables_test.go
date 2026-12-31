package backup

import (
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"monodb-backup/clog"

	"github.com/sirupsen/logrus"
)

func TestTableDumps(t *testing.T) {
	at := func(hour int) time.Time { return time.Date(2026, 12, 29, hour, 0, 0, 0, time.UTC) }
	files := []archivedFile{
		{"2026/12/shop/shop_orders-2026-12-29-010000.sql.gz", at(1)},
		{"Daily/Tue/shop/shop_orders-Tue.sql.7z", at(3)},
		{"Hourly/Tue/Tue-05/shop/shop_orders-Mon-Tue-05.sql.gz", at(5)}, // of the table orders-Mon
		{"Custom/Tue/Tue-05/shop/shop_a_b-Tue-05_30.sql.gz", at(6)},
		{"2026/12/shop/shop.meta", at(6)},
		{"2026/12/shop-2026-12-29-060000.sql.gz", at(6)},
		{"2026/12/shop_old/shop_old_x-2026-12-29-060000.sql.gz", at(6)},
		{"Daily/Tue/shop/shop_orders-Tue.sql.gz", at(9)},
	}
	want := map[string][]archivedFile{"orders": {files[1], files[0]}, "orders-Mon": {files[2]}, "a_b": {files[3]}}
	if got := tableDumps(files, "shop", at(8)); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestSkippedByRun(t *testing.T) {
	f := func(hours ...int) (list []archivedFile) {
		for _, h := range hours {
			list = append(list, archivedFile{modified: time.Date(2026, 12, 29, h, 0, 0, 0, time.UTC)})
		}
		return list
	}
	dumps := map[string][]archivedFile{"a": f(20, 10, 1), "b": f(11, 2), "gone": f(3), "new": f(21)}
	for name, want := range map[string]bool{"a": false, "b": false, "gone": true, "new": false} {
		if got := skippedByRun(dumps, name); got != want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

func TestDumpHead(t *testing.T) {
	text := "-- Table structure for table `items`\nCREATE TABLE `items` (\n  `id` int COMMENT 'CONSTRAINT `x` FOREIGN KEY (`a`) REFERENCES `no` (`id`) ON DELETE CASCADE',\n" +
		"  CONSTRAINT `a` FOREIGN KEY (`o`) REFERENCES `or``ders` (`id`) ON DELETE CASCADE ON UPDATE CASCADE,\n" +
		"  CONSTRAINT `b` FOREIGN KEY (`c`, `d`) REFERENCES `customers` (`id`, `e`) ON DELETE SET NULL,\n" +
		"  CONSTRAINT `c` FOREIGN KEY (`p`) REFERENCES `products` (`id`),\n" +
		"  CONSTRAINT `d` FOREIGN KEY (`p`) REFERENCES `other`.`products` (`id`) ON DELETE CASCADE\n) ENGINE=InnoDB;\n\n--\n-- Dumping data for table `items`\n--\nINSERT"
	var h dumpHead
	var err error
	for i := 0; i < len(text) && err == nil; i += 7 {
		_, err = h.Write([]byte(text[i:min(i+7, len(text))]))
	}
	if !errors.Is(err, errEnough) || !h.done || h.view {
		t.Fatalf("done %v, view %v, %v", h.done, h.view, err)
	}
	if want := []parentKey{{"or`ders", true}, {"customers", false}}; !reflect.DeepEqual(h.parentKeys(), want) {
		t.Fatalf("got %v, want %v", h.parentKeys(), want)
	}
}

func TestMentions(t *testing.T) {
	for _, tc := range []struct {
		statement, table string
		want             bool
	}{
		{"TRUNCATE TABLE orders", "orders", true},
		{"ALTER TABLE shop.`orders` ADD x INT", "orders", true},
		{"ALTER TABLE old_orders ADD orders_x INT", "orders", false},
		{"DROP TABLE orders2, orders", "orders", true},
		{"DROP DATABASE x", "orders", true},
	} {
		if got := mentions(tc.statement, tc.table); got != tc.want {
			t.Errorf("%q, %s: got %v", tc.statement, tc.table, got)
		}
	}
}

func TestTablePlan(t *testing.T) {
	set := func(names ...string) map[string]bool {
		m := map[string]bool{}
		for _, n := range names {
			m[n] = true
		}
		return m
	}
	// plan has one dump at each point, and in between the changes given: rows, and deleted ones.
	plan := func(tables []string, keys map[string][]parentKey, changed, removed []string) *tablePlan {
		p := &tablePlan{dumps: map[string]tableDump{}}
		for i, name := range tables {
			p.points = append(p.points, point{0, int64(i)})
			p.dumps[name] = tableDump{table: name, at: point{0, int64(i)}, keys: keys[name], view: name == "v"}
			if i > 0 {
				p.segs = append(p.segs, segment{set(strings.Fields(changed[i-1])...), set(strings.Fields(removed[i-1])...), set()})
			}
		}
		return p
	}
	items := map[string][]parentKey{"items": {{"orders", true}}, "orders": {{"customers", true}}}

	for _, tc := range []struct {
		name             string
		tables           []string
		changed, removed []string
		parent           string // of tooNew
		stages           map[string]int
	}{
		{"nothing happened: one stage", []string{"orders", "items"}, []string{""}, []string{""}, "", map[string]int{"orders": 1, "items": 1}},
		{"parent first", []string{"orders", "items"}, []string{"orders"}, []string{"orders"}, "", map[string]int{"orders": 0, "items": 1}},
		{"only new rows in the parent", []string{"items", "orders"}, []string{"orders"}, []string{""}, "", map[string]int{"items": 1, "orders": 1}},
		{"rows removed from the parent", []string{"items", "orders"}, []string{"orders"}, []string{"orders"}, "orders", nil},
		{"a cascade into the parent", []string{"customers", "items", "orders"}, []string{"", "customers"}, []string{"", "customers"}, "orders", nil},
		{"another table changed", []string{"a", "b", "c"}, []string{"a", "b"}, []string{"a", "b"}, "", map[string]int{"a": 0, "b": 0, "c": 0}},
		{"both tables changed", []string{"a", "b", "c"}, []string{"a b", "b"}, []string{"", ""}, "", map[string]int{"a": 0, "b": 1, "c": 1}},
		{"views wait for tables", []string{"v", "a", "b"}, []string{"", "a b"}, []string{"", ""}, "", map[string]int{"a": 1, "b": 2, "v": 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := plan(tc.tables, items, tc.changed, tc.removed)
			if parent, _ := p.tooNew(); parent != tc.parent {
				t.Fatalf("tooNew gave %q, want %q", parent, tc.parent)
			}
			if tc.parent != "" {
				return
			}
			if p.setStages(); !reflect.DeepEqual(p.stage, tc.stages) {
				t.Fatalf("got %v, want %v", p.stage, tc.stages)
			}
		})
	}
}

func TestRotatedCopyOfTables(t *testing.T) {
	old, oldDate, oldConfig := params.Rotation, dateNow, params.BackupAsTables
	defer func() {
		params.Rotation, dateNow, params.BackupAsTables, dueCopies = old, oldDate, oldConfig, map[string]string{}
	}()
	params.BackupAsTables, params.Rotation.Suffix = true, "hour"
	dateNow = rightNow{day: "Mon", hour: "Mon-15"}
	dueCopies = map[string]string{rotatedMarkerPath("my-shop", "x"): "Weekly/my-shop-week_53"}
	for dst, want := range map[string]string{
		"a.b/Hourly/Mon/Mon-15/my-shop/my-shop.meta":                   "Weekly/my-shop/my-shop-week_53.meta",
		"a.b/Hourly/Mon/Mon-15/my-shop/my-shop_c.d-Mon-15.sql.gz":      "Weekly/my-shop/my-shop_c.d-week_53.sql.gz",
		"a.b/Hourly/Mon/Mon-15/my-shop/my-shop_x-Mon-15-Mon-15.sql.7z": "Weekly/my-shop/my-shop_x-Mon-15-week_53.sql.7z",
	} {
		if due, got := rotatedCopy("my-shop", dst, "x"); !due || got != want {
			t.Errorf("%s: %v %s, want %s", dst, due, got, want)
		}
	}
}

func TestUnknownUsersOnly(t *testing.T) {
	old := logger
	defer func() { logger = old }()
	logger = &clog.CustomLogger{Logger: logrus.New()}
	logger.SetOutput(io.Discard)
	unknown := "mariadb-dump: Couldn't execute 'SHOW CREATE USER 'root'@'db1'': Can't find any matching row in the user table (1133)\nmariadb-dump: Couldn't execute 'SHOW GRANTS FOR 'root'@'db1'': There is no such grant defined for user 'root' on host 'db1' (1141)"
	if !unknownUsersOnly("mysql", unknown) {
		t.Error("users that the server ignores failed the dump")
	}
	for _, message := range []string{"", unknown + "\nmariadb-dump: Got error: 2013: Lost connection to server", "mariadb-dump: Couldn't execute 'SHOW CREATE USER 'a'@'%'': Access denied (1227)"} {
		if unknownUsersOnly("mysql", message) {
			t.Errorf("accepted %q", message)
		}
	}
}
