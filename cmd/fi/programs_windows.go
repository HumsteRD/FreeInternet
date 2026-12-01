package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// runningCopies — номера запущенных процессов этой программы. У программ на Chromium их
// несколько: главный и по одному на окно и службу.
func runningCopies(exe string) []uint32 {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snap)
	exe = longPath(exe)
	var session uint32
	if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &session); err != nil {
		return nil
	}
	name := strings.ToLower(filepath.Base(exe))
	var pids []uint32
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		// Отсев по имени файла — чтобы не открывать каждый процесс. Имя с «~» может быть коротким
		// именем того же файла (FITEST~1.EXE): такие проверяются по полному пути.
		if file := strings.ToLower(windows.UTF16ToString(e.ExeFile[:])); file != name && !strings.Contains(file, "~") && !strings.Contains(name, "~") {
			continue
		}
		var processSession uint32
		if windows.ProcessIdToSessionId(e.ProcessID, &processSession) != nil || processSession != session {
			continue
		}
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, e.ProcessID)
		if err != nil {
			continue
		}
		if matchesProgram(h, exe) {
			pids = append(pids, e.ProcessID)
		}
		windows.CloseHandle(h)
	}
	return pids
}

func matchesProgram(h windows.Handle, exe string) bool {
	buf := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &size) != nil {
		return false
	}
	path := windows.UTF16ToString(buf[:size])
	if strings.EqualFold(longPath(path), exe) {
		return true
	}
	// Expanding an 8.3 name can fail when an intermediate directory can't be listed.
	if strings.Contains(exe, "~") || strings.Contains(path, "~") {
		if strings.EqualFold(shortPath(path), shortPath(exe)) {
			return true
		}
	}
	return false
}

// longPath — путь в полном виде. Windows знает файл и под коротким именем
// («C:\Users\RUNNER~1\…» вместо «C:\Users\runneradmin\…»): это один файл, а сравнение
// строк сочло бы их разными, и работающая программа осталась бы незамеченной.
func longPath(p string) string {
	from, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return p
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetLongPathName(from, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) > len(buf) {
		return p
	}
	return windows.UTF16ToString(buf[:n])
}

func shortPath(p string) string {
	from, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return p
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetShortPathName(from, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) >= len(buf) {
		return p
	}
	return windows.UTF16ToString(buf[:n])
}

// closeCopies завершает процессы программы и ждёт до трёх секунд, пока они исчезнут: иначе
// новый запуск передал бы управление прежнему экземпляру, и прокси программа бы не узнала.
func closeCopies(exe string, pids []uint32) error {
	exe = longPath(exe)
	var handles []windows.Handle
	defer func() {
		for _, h := range handles {
			windows.CloseHandle(h)
		}
	}()
	for _, pid := range pids {
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, pid)
		if err == windows.ERROR_INVALID_PARAMETER {
			continue // The process already exited.
		}
		if err != nil {
			return err
		}
		if !matchesProgram(h, exe) {
			windows.CloseHandle(h)
			continue
		}
		handles = append(handles, h)
		if err := windows.TerminateProcess(h, 0); err != nil {
			if state, _ := windows.WaitForSingleObject(h, 0); state != windows.WAIT_OBJECT_0 {
				return err
			}
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for _, h := range handles {
		wait := max(0, time.Until(deadline))
		state, err := windows.WaitForSingleObject(h, uint32(wait.Milliseconds()))
		if err != nil {
			return err
		}
		if state != windows.WAIT_OBJECT_0 {
			return fmt.Errorf("программа не закрылась за 3 секунды")
		}
	}
	return nil
}
