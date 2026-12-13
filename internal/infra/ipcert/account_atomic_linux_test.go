package ipcert

import (
	"bytes"
	"encoding/binary"
	"testing"

	"golang.org/x/sys/unix"
)

// 在私有临时目录观察账号创建事件。最终文件名一旦出现就不能仍在写入。
func TestIPAccountPublishedAfterWrite(t *testing.T) {
	dir := privateDir(t)
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Skip("缺少 inotify")
	}
	defer unix.Close(fd)
	if _, err = unix.InotifyAddWatch(fd, dir, unix.IN_MODIFY|unix.IN_CREATE|unix.IN_MOVED_TO); err != nil {
		t.Fatal(err)
	}
	if _, err = accountKey(dir); err != nil {
		t.Fatal(err)
	}
	var buf [8192]byte
	n, err := unix.Read(fd, buf[:])
	if err != nil {
		t.Fatal(err)
	}
	published := false
	for p := 0; p+unix.SizeofInotifyEvent <= n; {
		mask := binary.NativeEndian.Uint32(buf[p+4:])
		size := int(binary.NativeEndian.Uint32(buf[p+12:]))
		p += unix.SizeofInotifyEvent
		if string(bytes.TrimRight(buf[p:p+size], "\x00")) == accountFile {
			published = true
			if mask&unix.IN_MODIFY != 0 {
				t.Fatal("账号文件在最终路径上直接写入，中断可能留下残缺文件")
			}
		}
		p += size
	}
	if !published {
		t.Fatal("未检测到账号发布")
	}
}
