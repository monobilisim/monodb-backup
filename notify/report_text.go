package notify

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// reportText holds the words of the run report in one language. Fields with a verb are
// format strings.
type reportText struct {
	lang      string
	decimal   string // decimal separator
	thousands string // thousands separator
	date      string // time layout of a date
	weekdays  [7]string

	Title       string
	Subject     string // status, host, date
	StatusOK    string
	StatusWarn  string
	StatusFail  string
	HeadOK      string
	HeadWarn    string
	HeadFail    string
	Duration    string
	TotalSize   string
	Files       string
	Errors      string
	DiskUsage   string
	ShareUsage  string
	DiskSummary string // used, size, free
	DiskPercent string // percent used
	Details     string
	Engine      string
	Location    string
	Targets     string
	Start       string
	End         string
	Encryption  string
	EncNone     string
	Databases   string
	Database    string
	Status      string
	Size        string
	DBOK        string
	DBPartial   string
	DBFailed    string
	TablesFail  string // count, names
	UploadFail  string // target
	UploadPart  string // target, done, total
	Retried     string
	ErrorsTitle string // count
	ErrorsFirst string // count shown
	Footer      string // time zone
	FooterLog   string
	Hours       string // hours, minutes
	Minutes     string // minutes, seconds
	Seconds     string // seconds
}

var textEN = reportText{
	lang:      "en",
	decimal:   ".",
	thousands: ",",
	date:      "2006-01-02",
	weekdays:  [7]string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"},

	Title:       "Database Backup Report",
	Subject:     "[%s] Database backup - %s - %s",
	StatusOK:    "SUCCESS",
	StatusWarn:  "WARNING",
	StatusFail:  "FAILED",
	HeadOK:      "✔ Backup completed successfully",
	HeadWarn:    "⚠ Backup completed, with errors in the log",
	HeadFail:    "✖ Backup completed with errors",
	Duration:    "Duration",
	TotalSize:   "Total size",
	Files:       "Files",
	Errors:      "Errors",
	DiskUsage:   "Disk usage",
	ShareUsage:  "Share usage",
	DiskSummary: "%s / %s · %s free",
	DiskPercent: "%d%% used",
	Details:     "Details",
	Engine:      "Database engine",
	Location:    "Location",
	Targets:     "Remote targets",
	Start:       "Start",
	End:         "End",
	Encryption:  "Encryption",
	EncNone:     "None",
	Databases:   "Databases",
	Database:    "Database",
	Status:      "Status",
	Size:        "Size",
	DBOK:        "Completed",
	DBPartial:   "Partial",
	DBFailed:    "Failed",
	TablesFail:  "%d table(s) failed: %s",
	UploadFail:  "Upload to %s failed",
	UploadPart:  "%s: %d of %d files uploaded",
	Retried:     "Retried",
	ErrorsTitle: "Errors (%d)",
	ErrorsFirst: "Showing the first %d errors; the attached log has all of them.",
	Footer:      "This report was generated automatically by monodb-backup. Times are in the server's time zone (%s).",
	FooterLog:   "The log of this run is attached.",
	Hours:       "%d h %d min",
	Minutes:     "%d min %d s",
	Seconds:     "%d s",
}

var textTR = reportText{
	lang:      "tr",
	decimal:   ",",
	thousands: ".",
	date:      "02.01.2006",
	weekdays:  [7]string{"Pazar", "Pazartesi", "Salı", "Çarşamba", "Perşembe", "Cuma", "Cumartesi"},

	Title:       "Veritabanı Yedek Raporu",
	Subject:     "[%s] Veritabanı yedeği - %s - %s",
	StatusOK:    "BAŞARILI",
	StatusWarn:  "UYARI",
	StatusFail:  "HATALI",
	HeadOK:      "✔ Yedek başarıyla tamamlandı",
	HeadWarn:    "⚠ Yedek tamamlandı, logda hata kayıtları var",
	HeadFail:    "✖ Yedek hatalarla tamamlandı",
	Duration:    "Süre",
	TotalSize:   "Toplam boyut",
	Files:       "Dosya",
	Errors:      "Hata",
	DiskUsage:   "Disk doluluğu",
	ShareUsage:  "Paylaşım doluluğu",
	DiskSummary: "%s / %s · %s boş",
	DiskPercent: "%%%d dolu",
	Details:     "Ayrıntılar",
	Engine:      "Veritabanı sistemi",
	Location:    "Hedef konum",
	Targets:     "Uzak hedefler",
	Start:       "Başlangıç",
	End:         "Bitiş",
	Encryption:  "Şifreleme",
	EncNone:     "Yok",
	Databases:   "Veritabanları",
	Database:    "Veritabanı",
	Status:      "Durum",
	Size:        "Boyut",
	DBOK:        "Tamamlandı",
	DBPartial:   "Kısmi",
	DBFailed:    "Hata",
	TablesFail:  "%d tablo alınamadı: %s",
	UploadFail:  "%s hedefine yüklenemedi",
	UploadPart:  "%s: %d/%d dosya yüklendi",
	Retried:     "Yeniden denendi",
	ErrorsTitle: "Hatalar (%d)",
	ErrorsFirst: "İlk %d hata gösterilmektedir, tamamı ekteki logda yer almaktadır.",
	Footer:      "Bu rapor monodb-backup tarafından otomatik oluşturulmuştur. Saatler sunucu saatidir (%s).",
	FooterLog:   "Bu çalıştırmanın yedek logu ektedir.",
	Hours:       "%d sa %d dk",
	Minutes:     "%d dk %d sn",
	Seconds:     "%d sn",
}

// textFor returns the report's words in lang, English unless lang is tr.
func textFor(lang string) *reportText {
	if strings.EqualFold(strings.TrimSpace(lang), "tr") {
		return &textTR
	}
	return &textEN
}

func (t *reportText) dateOf(tm time.Time) string     { return tm.Format(t.date) }
func (t *reportText) dateTimeOf(tm time.Time) string { return tm.Format(t.date + " 15:04:05") }
func (t *reportText) weekday(tm time.Time) string    { return t.weekdays[tm.Weekday()] }

func (t *reportText) count(n int) string {
	s := strconv.Itoa(n)
	if n < 0 {
		return s
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + t.thousands + s[i:]
	}
	return s
}

// size gives a byte count in binary units, as df and du do.
func (t *reportText) size(b int64) string {
	if b < 1024 {
		return strconv.FormatInt(b, 10) + " B"
	}
	units := []string{"KB", "MB", "GB", "TB", "PB"}
	v, i := float64(b)/1024, 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	return strings.Replace(strconv.FormatFloat(v, 'f', 1, 64), ".", t.decimal, 1) + " " + units[i]
}

func (t *reportText) duration(d time.Duration) string {
	s := int(d.Round(time.Second) / time.Second)
	switch {
	case s >= 3600:
		return fmt.Sprintf(t.Hours, s/3600, s%3600/60)
	case s >= 60:
		return fmt.Sprintf(t.Minutes, s/60, s%60)
	default:
		return fmt.Sprintf(t.Seconds, s)
	}
}
