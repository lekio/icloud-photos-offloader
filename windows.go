//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	modole32                              = windows.NewLazySystemDLL("ole32.dll")
	modshell32                            = windows.NewLazySystemDLL("shell32.dll")
	procSHGetPropertyStoreFromParsingName = modshell32.NewProc("SHGetPropertyStoreFromParsingName")
	procPropVariantClear                  = modole32.NewProc("PropVariantClear")
)

var (
	iidIPropertyStore = windows.GUID{Data1: 0x886d8eeb, Data2: 0x8cf2, Data3: 0x4446, Data4: [8]byte{0x8d, 0x02, 0xcd, 0xba, 0x1d, 0xbd, 0xcf, 0x99}}
	pkeyItemDate      = PROPERTYKEY{fmtid: windows.GUID{Data1: 0xf7db74b4, Data2: 0x4287, Data3: 0x4103, Data4: [8]byte{0xaf, 0xba, 0xf1, 0xb1, 0x3d, 0xcd, 0x75, 0xcf}}, pid: 100}
)

type PROPERTYKEY struct {
	fmtid windows.GUID
	pid   uint32
}

type PROPVARIANT struct {
	vt         uint16
	wReserved1 uint16
	wReserved2 uint16
	wReserved3 uint16
	data       int64
}

func getICloudSource() string {
	defaultFallback := filepath.Join(os.Getenv("USERPROFILE"), "Pictures", "iCloud Photos", "Photos")

	k, err := registry.OpenKey(registry.CURRENT_USER, `SOFTWARE\Apple Inc.\Internet Services`, registry.QUERY_VALUE)
	if err != nil {
		return defaultFallback
	}
	defer k.Close()

	path, _, err := k.GetStringValue("PhotosFolderPath")
	if err != nil || strings.TrimSpace(path) == "" {
		return defaultFallback
	}

	return path
}

func diskFreeBytes(path string) (int64, error) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var avail, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &avail, &total, &free); err != nil {
		return 0, err
	}
	return int64(avail), nil
}

const fileAttrRecallOnDataAccess = uint32(0x00400000)

func isCloudPlaceholder(path string) bool {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return false
	}
	return attrs&fileAttrRecallOnDataAccess != 0
}

func getShellItemDate(fullPath string) (time.Time, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	errInit := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED)
	if errInit == nil {
		defer windows.CoUninitialize()
	} else if errno, ok := errInit.(syscall.Errno); ok && errno == 1 {
		defer windows.CoUninitialize()
	}

	absPath, err := filepath.Abs(fullPath)
	if err != nil {
		return time.Time{}, err
	}

	pathPtr, err := windows.UTF16PtrFromString(absPath)
	if err != nil {
		return time.Time{}, err
	}

	var pStore **uintptr
	hr, _, _ := procSHGetPropertyStoreFromParsingName.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		0,
		0x8, // GPS_FASTPROPERTIESONLY (0x8) prevents trigger downloads on placeholders
		uintptr(unsafe.Pointer(&iidIPropertyStore)),
		uintptr(unsafe.Pointer(&pStore)),
	)
	if hr != 0 || pStore == nil {
		return time.Time{}, fmt.Errorf("SHGetPropertyStoreFromParsingName failed: hr=0x%x", hr)
	}

	vtable := *pStore
	getVTableMethod := func(index uintptr) uintptr {
		methodPtr := unsafe.Pointer(uintptr(unsafe.Pointer(vtable)) + index*unsafe.Sizeof(uintptr(0)))
		return *(*uintptr)(methodPtr)
	}

	defer syscall.SyscallN(
		getVTableMethod(2), // IUnknown::Release
		uintptr(unsafe.Pointer(pStore)),
	)

	var propvar PROPVARIANT

	hr, _, _ = syscall.SyscallN(
		getVTableMethod(5), // IPropertyStore::GetValue
		uintptr(unsafe.Pointer(pStore)),
		uintptr(unsafe.Pointer(&pkeyItemDate)),
		uintptr(unsafe.Pointer(&propvar)),
	)
	if hr != 0 {
		return time.Time{}, fmt.Errorf("GetValue failed: hr=0x%x", hr)
	}
	// Defer clear AFTER checking hr == 0 to avoid zero-memory cleanup panics
	defer procPropVariantClear.Call(uintptr(unsafe.Pointer(&propvar)))

	if propvar.vt != 64 { // VT_FILETIME
		return time.Time{}, fmt.Errorf("not a FILETIME, vt=%d", propvar.vt)
	}

	const epochOffset = int64(116444736000000000)
	if propvar.data < epochOffset {
		return time.Time{}, fmt.Errorf("invalid FILETIME timestamp")
	}

	unixNano := (propvar.data - epochOffset) * 100
	return time.Unix(0, unixNano), nil
}

func collectFiles(ctx context.Context, root string) ([]entry, error) {
	var files []entry
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if err != nil || d.IsDir() {
			return nil
		}
		if !isMediaExt(strings.ToLower(filepath.Ext(d.Name()))) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}

		var bestDate time.Time
		if sys, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
			ctime := time.Unix(0, sys.CreationTime.Nanoseconds())
			mtime := info.ModTime()

			if !ctime.IsZero() && ctime.Before(mtime) {
				bestDate = ctime
			}
		}

		if bestDate.IsZero() {
			shellDate, shellErr := getShellItemDate(path)
			if shellErr != nil || shellDate.IsZero() {
				bestDate = info.ModTime()
			} else {
				bestDate = shellDate
			}
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return fmt.Errorf("failed to compute relative path for %s: %w", path, err)
		}

		files = append(files, entry{
			srcPath:       path,
			relPath:       rel,
			modTime:       bestDate,
			size:          info.Size(),
			isPlaceholder: isCloudPlaceholder(path),
		})
		return nil
	})
	return files, err
}

// Dev Decision here: Keeping PowerShell batch invocation;
func MoveToRecycleBinBatch(paths []string) (int, error) {
	if len(paths) == 0 {
		return 0, nil
	}

	tmp, err := os.CreateTemp("", "recycle_*.txt")
	if err != nil {
		return len(paths), fmt.Errorf("tempfile: %w", err)
	}
	defer os.Remove(tmp.Name())

	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		fmt.Fprintln(tmp, abs)
	}
	tmp.Close()

	psScript := fmt.Sprintf(`
		$shell = New-Object -ComObject Shell.Application
		$failed = 0
		$paths = Get-Content -LiteralPath '%s' -ReadCount 0
		foreach ($path in $paths) {
			if ([string]::IsNullOrWhiteSpace($path)) { continue }
			$item = $shell.NameSpace(0).ParseName($path)
			if ($null -ne $item) {
				$item.InvokeVerb('delete')
			} else {
				Write-Error "Item not found: $path"
				$failed++
			}
		}
		exit $failed
	`, strings.ReplaceAll(tmp.Name(), "'", "''"))

	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", psScript)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			failedCount := exitErr.ExitCode()
			return failedCount, fmt.Errorf("recycle bin operation reported %d failures: %w", failedCount, err)
		}
		return len(paths), fmt.Errorf("batch delete failed: %w", err)
	}
	return 0, nil
}
