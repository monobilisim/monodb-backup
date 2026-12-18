package notify

import "testing"

func TestShareFromMounts(t *testing.T) {
	mounts := "/dev/sda1 / ext4 rw 0 0\n" +
		"//fs01/Yedek\\040Arsiv /mnt/backup cifs rw 0 0\n" +
		"nas:/export /mnt/nfs nfs4 rw 0 0\n"
	tests := []struct{ path, want string }{
		{"/mnt/backup/Daily/Fri", `\\fs01\Yedek Arsiv\Daily\Fri`},
		{"/mnt/backup", `\\fs01\Yedek Arsiv`},
		{"/mnt/nfs/Daily", "nas:/export/Daily"},
		{"/mnt/backup2/Daily", ""},
		{"/var/backups", ""},
	}
	for _, test := range tests {
		if got := shareFromMounts(test.path, mounts); got != test.want {
			t.Errorf("shareFromMounts(%q) = %q, want %q", test.path, got, test.want)
		}
	}
}
