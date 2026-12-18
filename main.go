package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type entry struct {
	srcPath       string
	relPath       string
	modTime       time.Time
	size          int64
	isPlaceholder bool
}

type row struct {
	action    string
	srcPath   string
	dstPath   string
	sizeBytes int64
	modTime   time.Time
	sha256Src string
	sha256Dst string
	verified  bool
	deleted   bool
}

func green(s string) string  { return fmt.Sprintf("\x1b[1;32m%s\x1b[0m", s) }
func red(s string) string    { return fmt.Sprintf("\x1b[1;31m%s\x1b[0m", s) }
func yellow(s string) string { return fmt.Sprintf("\x1b[1;33m%s\x1b[0m", s) }
func fmtGB(b int64) string   { return fmt.Sprintf("%.3f GB", float64(b)/float64(1<<30)) }

// .aae sidecars are excluded: iCloud for Windows only syncs the flattened
// output image, making the sidecar meaningless outside the Apple ecosystem.
func isMediaExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".heic", ".heif", ".jpg", ".jpeg", ".dng", ".png", ".mov", ".mp4":
		return true
	}
	return false
}

// Network reachability matters here because the Windows Cloud Files API may
// need to hydrate on-demand placeholders by pulling data from iCloud servers.
func checkNetwork() bool {
	c, err := net.DialTimeout("tcp", "www.icloud.com:443", 6*time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func prompt(r *bufio.Reader, msg string) bool {
	fmt.Printf("%s [y/n]: ", msg)

	line, err := r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(line), "y")
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr ctxReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.Read(p)
}

// (Apple ISOBMFF)
func isValidMagicNumber(ext string, header []byte) bool {
	if len(header) < 12 {
		return false
	}
	switch strings.ToLower(ext) {
	case ".jpg", ".jpeg":
		return header[0] == 0xFF && header[1] == 0xD8 && header[2] == 0xFF
	case ".png":
		return header[0] == 0x89 && header[1] == 0x50 && header[2] == 0x4E && header[3] == 0x47
	case ".dng":
		isII := header[0] == 0x49 && header[1] == 0x49 && header[2] == 0x2A && header[3] == 0x00
		isMM := header[0] == 0x4D && header[1] == 0x4D && header[2] == 0x00 && header[3] == 0x2A
		return isII || isMM
	case ".heic", ".heif", ".mov", ".mp4":
		if header[4] != 'f' || header[5] != 't' || header[6] != 'y' || header[7] != 'p' {
			return false
		}
		brand := strings.TrimSpace(string(header[8:12]))
		switch brand {
		case "heic", "heix", "mif1", "msf1", "hevc", "hevx", "qt", "mp41", "mp42", "isom", "iso2", "avc1", "hvc1":
			return true
		default:
			return false
		}
	default:
		return true
	}
}

// copyBufSize balances syscall overhead against memory use: 4 MiB cuts
// Read/Write calls by 128x vs io.Copy's 32 KiB default, which matters most
// when hydrating placeholders over the Cloud Files API.
const copyBufSize = 4 << 20

func hashFile(ctx context.Context, path string) (string, error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	buf := make([]byte, copyBufSize)
	if _, err := io.CopyBuffer(h, ctxReader{ctx: ctx, r: f}, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyWithHash(ctx context.Context, src, dst string, modTime time.Time) (string, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", fmt.Errorf("mkdir: %w", err)
	}

	if _, err := os.Lstat(dst); err == nil {
		return "", fmt.Errorf("destination already exists: %s", dst)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("check destination: %w", err)
	}

	out, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".partial-*")
	if err != nil {
		return "", fmt.Errorf("create temp destination: %w", err)
	}
	tmp := out.Name()
	committed := false

	defer func() {
		_ = out.Close()
		if !committed {
			_ = os.Remove(tmp)
		}
	}()

	in, err := os.Open(src)
	if err != nil {
		return "", fmt.Errorf("open src: %w", err)
	}
	defer in.Close()

	header := make([]byte, 16)
	n, err := in.Read(header)
	if err != nil || n < 12 {
		return "", fmt.Errorf("unreadable file (potential corruption)")
	}
	if !isValidMagicNumber(filepath.Ext(src), header[:n]) {
		return "", fmt.Errorf("invalid or corrupt header for format %s", filepath.Ext(src))
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("seek source: %w", err)
	}

	h := sha256.New()
	buf := make([]byte, copyBufSize)

	if _, err := io.CopyBuffer(out, io.TeeReader(ctxReader{ctx: ctx, r: in}, h), buf); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("copy: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := out.Sync(); err != nil {
		return "", fmt.Errorf("sync temp destination: %w", err)
	}
	if err := os.Chtimes(tmp, modTime, modTime); err != nil {
		return "", fmt.Errorf("set temp timestamps: %w", err)
	}
	if err := out.Close(); err != nil {
		return "", fmt.Errorf("close temp destination: %w", err)
	}

	if _, err := os.Lstat(dst); err == nil {
		return "", fmt.Errorf("destination appeared before commit: %s", dst)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("check destination before commit: %w", err)
	}

	if err := os.Rename(tmp, dst); err != nil {
		return "", fmt.Errorf("commit temp destination: %w", err)
	}

	committed = true
	return hex.EncodeToString(h.Sum(nil)), nil
}

func uniquePath(path string) (string, error) {
	ext := filepath.Ext(path)
	base := strings.TrimSuffix(path, ext)

	for i := 1; ; i++ {
		candidate := fmt.Sprintf("%s_(%d)%s", base, i, ext)

		_, err := os.Stat(candidate)
		switch {
		case err == nil:
			continue
		case os.IsNotExist(err):
			return candidate, nil
		default:
			return "", fmt.Errorf("check collision path %q: %w", candidate, err)
		}
	}
}

func writeManifest(path string, rows []row) (err error) {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	w := csv.NewWriter(f)
	if err := w.Write([]string{"action", "src_path", "dst_path", "size_bytes", "mtime", "sha256_src", "sha256_dst", "verified", "deleted"}); err != nil {
		return err
	}
	for _, r := range rows {
		if err := w.Write([]string{
			r.action, r.srcPath, r.dstPath,
			fmt.Sprintf("%d", r.sizeBytes),
			r.modTime.Format(time.RFC3339),
			r.sha256Src, r.sha256Dst,
			fmt.Sprintf("%t", r.verified),
			fmt.Sprintf("%t", r.deleted),
		}); err != nil {
			return err
		}
	}
	w.Flush()
	return w.Error()
}

func main() {
	stdin := bufio.NewReader(os.Stdin)
	targetGB := flag.Float64("target", 43.0, "iCloud size target in GB (default: 43)")
	defaultSrc := getICloudSource()
	src := flag.String("src", defaultSrc, "iCloud Photos source folder")
	dst := flag.String("dst", "", "Destination folder [required]")
	softDelete := flag.Bool("softdelete", false, "Move sources to Windows Recycle Bin")
	permanentDelete := flag.Bool("delete", false, "Permanently delete sources")
	flag.Parse()
	targetBytes := int64(*targetGB * 1024 * 1024 * 1024)

	if *dst == "" {
		fmt.Fprintln(os.Stderr, red("Error: -dst required. Ex: -dst D:\\Archive\\iCloud"))
		os.Exit(1)
	}
	if *softDelete && *permanentDelete {
		fmt.Fprintln(os.Stderr, red("Error: Cannot use -softdelete and -delete together."))
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt)
	go func() {
		<-sigChan
		fmt.Println(yellow("\n\n[!] Interrupt requested. Stopping (cleaning incomplete files)..."))
		cancel()
	}()

	sep := strings.Repeat("═", 56)
	fmt.Println(sep)
	fmt.Println("  iCloud Offloader — pre-flight")
	fmt.Println(sep)

	if _, err := os.Stat(*src); err != nil {
		fmt.Fprintf(os.Stderr, "%s Source inaccessible: %v\n", red("[✗]"), err)
		os.Exit(1)
	}
	fmt.Printf("%s Source      : %s\n", green("[✓]"), *src)

	if _, err := os.Stat(*dst); err != nil {
		fmt.Fprintf(os.Stderr, "%s Destination inaccessible: %v\n", red("[✗]"), err)
		os.Exit(1)
	}
	fmt.Printf("%s Destination : %s\n", green("[✓]"), *dst)

	if checkNetwork() {
		fmt.Printf("%s Network (www.icloud.com:443) : Online\n", green("[✓]"))
	} else {
		fmt.Printf("%s No Apple network access detected.\n", yellow("[!]"))
		fmt.Println("    iCloud placeholders may not be downloadable.")
		if !prompt(stdin, "    Continue anyway?") {
			os.Exit(0)
		}
	}

	fmt.Printf("\n%s Scanning iCloud Photos folder...", yellow("[…]"))
	allFiles, err := collectFiles(ctx, *src)
	if err != nil {
		fmt.Printf("\n")
		fmt.Fprintf(os.Stderr, "%s Scan Error: %v\n", red("[✗]"), err)
		os.Exit(1)
	}

	var totalSize int64
	var nPlaceholders int
	for _, f := range allFiles {
		totalSize += f.size
		if f.isPlaceholder {
			nPlaceholders++
		}
	}

	sort.Slice(allFiles, func(i, j int) bool {
		return allFiles[i].modTime.Before(allFiles[j].modTime)
	})

	fmt.Printf("\r\033[K%s Scan complete: %d media files (%s)\n", green("[✓]"), len(allFiles), fmtGB(totalSize))
	if nPlaceholders > 0 {
		fmt.Printf("    (including %d placeholders)\n", nPlaceholders)
	}

	toOffload := totalSize - targetBytes
	if toOffload <= 0 {
		fmt.Printf("\n%s Total (%s) already under target of %.0f GB. Nothing to do.\n", green("[✓]"), fmtGB(totalSize), *targetGB)
		os.Exit(0)
	}

	var selected []entry
	var selectedSize int64
	for _, f := range allFiles {
		if selectedSize >= toOffload {
			break
		}

		selected = append(selected, f)
		selectedSize += f.size
	}

	usbFree, usbErr := diskFreeBytes(*dst)
	hostFree, hostErr := diskFreeBytes(*src)

	fmt.Println("\n" + strings.Repeat("─", 56))
	fmt.Printf("  Total iCloud          : %s (%d files)\n", fmtGB(totalSize), len(allFiles))
	fmt.Printf("  Target quota          : %.0f GB\n", *targetGB)
	fmt.Printf("  To offload            : %s (%d files)\n", fmtGB(selectedSize), len(selected))
	fmt.Printf("  Remaining after op.   : %s\n", fmtGB(totalSize-selectedSize))

	if len(selected) > 0 {
		fmt.Printf("  Selected period       : %s → %s\n",
			selected[0].modTime.Format("01/02/2006"),
			selected[len(selected)-1].modTime.Format("01/02/2006"))
	}

	if usbErr == nil {
		fmt.Printf("  Destination free space: %s\n", fmtGB(usbFree))
		if usbFree < selectedSize {
			fmt.Printf("\n%s Destination space insufficient! Need %s, available %s\n", red("[✗]"), fmtGB(selectedSize), fmtGB(usbFree))
			os.Exit(1)
		}
		fmt.Printf("  Destination space     : %s sufficient\n", green("[✓]"))
	}

	if hostErr == nil && nPlaceholders > 0 {
		fmt.Printf("  Host PC free (C:)     : %s\n", fmtGB(hostFree))
		if hostFree < (selectedSize + int64(2*1024*1024*1024)) {
			fmt.Printf("\n%s Local space insufficient!\n", red("[✗]"))
			fmt.Printf("      Windows must download %s of iCloud photos to this PC to\n", fmtGB(selectedSize))
			fmt.Printf("      copy them to destination, but only %s free.\n", fmtGB(hostFree))
			os.Exit(1)
		}
		fmt.Printf("  Host PC space         : %s sufficient for cache\n", green("[✓]"))
	}

	if *softDelete {
		fmt.Println(yellow("\n  [!] -softdelete flag is ACTIVE."))
		fmt.Println(yellow("      Verified source files will be moved to Recycle Bin."))
	} else if *permanentDelete {
		fmt.Println(red("\n  [!] WARNING: -delete flag is ACTIVE."))
		fmt.Println(red("      Verified source files will be PERMANENTLY deleted."))
	}
	fmt.Println(strings.Repeat("─", 56))

	if !prompt(stdin, "\nStart transfer?") {
		fmt.Println("Cancelled.")
		os.Exit(0)
	}

	fmt.Println()
	var manifest []row
	var nCopied, nSkipped, nRenamed, nErrors int
	var bytesCopied int64
	total := len(selected)

TRANSFER_LOOP:
	for i, f := range selected {
		if ctx.Err() != nil {
			break TRANSFER_LOOP
		}

		pct := float64(i+1) / float64(total) * 100
		dstPath := filepath.Join(*dst, f.relPath)
		r := row{srcPath: f.srcPath, dstPath: dstPath, sizeBytes: f.size, modTime: f.modTime}

		_, statErr := os.Stat(dstPath)
		switch {
		case os.IsNotExist(statErr):
			fmt.Printf("[%5.1f%%] COPY    %s\n", pct, f.relPath)
			h, err := copyWithHash(ctx, f.srcPath, dstPath, f.modTime)
			if err != nil {
				fmt.Fprintf(os.Stderr, "         %s %v\n", red("[✗]"), err)
				nErrors++
				if strings.Contains(strings.ToLower(err.Error()), "device is not ready") || strings.Contains(strings.ToLower(err.Error()), "device is busy") {
					fmt.Println(red("\n[FATAL] Device disconnected or unreadable. Stopping immediately."))
					break TRANSFER_LOOP
				}
				continue
			}
			r.action, r.sha256Src, r.dstPath = "copy", h, dstPath
			bytesCopied += f.size
			nCopied++

		case statErr != nil:
			fmt.Fprintf(os.Stderr, "[%5.1f%%] %s stat dst: %v\n", pct, red("[✗]"), statErr)
			nErrors++
			continue

		default:
			fmt.Printf("[%5.1f%%] CONFLICT %s — hash...\n", pct, f.relPath)
			hSrc, err := hashFile(ctx, f.srcPath)
			if err != nil {
				if ctx.Err() == nil {
					fmt.Fprintf(os.Stderr, "         %s hash src: %v\n", red("[✗]"), err)
					nErrors++
				}
				continue
			}
			hDst, err := hashFile(ctx, dstPath)
			if err != nil {
				if ctx.Err() == nil {
					fmt.Fprintf(os.Stderr, "         %s hash dst: %v\n", red("[✗]"), err)
					nErrors++
				}
				continue
			}
			if hSrc == hDst {
				fmt.Printf("         → SKIP exact duplicate\n")
				r.action, r.sha256Src, r.sha256Dst, r.verified = "skip", hSrc, hDst, true
				nSkipped++
			} else {
				fp, err := uniquePath(dstPath)
				if err != nil {
					fmt.Fprintf(os.Stderr, "         %s choose rename path: %v\n", red("[✗]"), err)
					nErrors++
					continue
				}
				rel, _ := filepath.Rel(*dst, fp)
				fmt.Printf("         → RENAME → %s\n", rel)
				h, err := copyWithHash(ctx, f.srcPath, fp, f.modTime)
				if err != nil {
					fmt.Fprintf(os.Stderr, "         %s rename copy: %v\n", red("[✗]"), err)
					nErrors++
					continue
				}
				r.action, r.sha256Src, r.dstPath = "rename", h, fp
				bytesCopied += f.size
				nCopied++
				nRenamed++
			}
		}
		manifest = append(manifest, r)
	}

	fmt.Printf("\n    Integrity verification (%d files, re-reading destination)...\n", nCopied)
	var nVerifOK, nVerifFail int
	var bytesVerifOK int64
	var failList []string

	for i := range manifest {
		if ctx.Err() != nil {
			break
		}
		r := &manifest[i]

		if r.action == "" || r.action == "skip" {
			continue
		}

		hDst, err := hashFile(ctx, r.dstPath)
		if err != nil {
			if ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "%s Read dst: %s — %v\n", red("[✗]"), r.dstPath, err)
				r.verified = false
				nVerifFail++
				failList = append(failList, r.srcPath)
			}
			continue
		}
		r.sha256Dst = hDst
		if hDst == r.sha256Src {
			r.verified = true
			nVerifOK++
			bytesVerifOK += r.sizeBytes
		} else {
			r.verified = false
			nVerifFail++
			failList = append(failList, r.srcPath)
			fmt.Printf("%s INTEGRITY FAIL: %s\n    src=%s\n    dst=%s\n", red("[✗]"), r.dstPath, r.sha256Src, hDst)
		}
	}

	manifestPath := filepath.Join(*dst, fmt.Sprintf("manifest_%s.csv", time.Now().Format("20060102_150405")))
	if err := writeManifest(manifestPath, manifest); err != nil {
		fmt.Fprintf(os.Stderr, "%s Manifest write failed: %v\n", yellow("[!]"), err)
	} else {
		fmt.Printf("%s Manifest saved: %s\n", green("[✓]"), filepath.Base(manifestPath))
	}

	var verifiedTotal int
	var verifiedBytes int64

	for _, r := range manifest {
		if r.verified && (r.action == "copy" || r.action == "rename" || r.action == "skip") {
			verifiedTotal++
			verifiedBytes += r.sizeBytes
		}
	}

	fmt.Println("\n" + sep)
	fmt.Println("  Final report")
	fmt.Println(sep)
	fmt.Printf("  Planned           : %d files (%s)\n", len(selected), fmtGB(selectedSize))
	fmt.Printf("  Copied            : %d files (%s)\n", nCopied, fmtGB(bytesCopied))
	fmt.Printf("  Ignored (dupes)   : %d\n", nSkipped)
	fmt.Printf("  Renamed           : %d conflicts\n", nRenamed)
	fmt.Printf("  Transfer errors   : %d\n", nErrors)
	if ctx.Err() != nil {
		fmt.Printf("  Status            : %s\n", red("USER INTERRUPTED"))
	}
	fmt.Println(strings.Repeat("─", 56))
	fmt.Printf("  Verified total    : %d files (%s)\n", verifiedTotal, fmtGB(verifiedBytes))
	fmt.Printf("    → Re-read post-copy : %d files (%s)\n", nVerifOK, fmtGB(bytesVerifOK))
	fmt.Printf("    → Skip hash match   : %d files\n", nSkipped)
	fmt.Printf("  Integrity FAIL    : %d\n", nVerifFail)
	fmt.Println(sep)

	if nVerifFail > 0 || nErrors > 0 || ctx.Err() != nil {
		fmt.Println(red("\n  ┌─────────────────────────────────────────────┐"))
		fmt.Println(red("  │  ⚠  ERRORS DETECTED                         │"))
		fmt.Println(red("  └─────────────────────────────────────────────┘"))
		if len(failList) > 0 {
			fmt.Println("\n  Verification failures (not deleted):")
			for _, p := range failList {
				fmt.Println("   ", p)
			}
		}
	} else {
		fmt.Println(green("\n  ┌─────────────────────────────────────────────┐"))
		fmt.Println(green("  │  ✓  INTEGRITY VERIFIED — perfect copy        │"))
		fmt.Println(green("  └─────────────────────────────────────────────┘"))
	}

	if (*softDelete || *permanentDelete) && verifiedTotal > 0 && ctx.Err() == nil {
		if nVerifFail > 0 {
			fmt.Printf("%s Partial deletion: %d verified files eligible, %d failures kept.\n",
				yellow("[!]"), verifiedTotal, nVerifFail)
		}
		var mode string
		if *softDelete {
			mode = "Windows Recycle Bin"
		} else {
			mode = "Permanent deletion"
		}
		fmt.Printf("\n    Purging sources (%d files to %s)...\n", verifiedTotal, mode)

		var nDeleted, nDeleteUnconfirmed int

		if *softDelete {
			var batch []string
			var batchIndices []int
			for i, r := range manifest {
				if r.verified && (r.action == "copy" || r.action == "rename" || r.action == "skip") {
					absSrc, err := filepath.Abs(r.srcPath)
					if err != nil {
						fmt.Fprintf(os.Stderr, "    %s Invalid absolute path: %s — %v\n", red("[✗]"), filepath.Base(r.srcPath), err)
						nDeleteUnconfirmed++
						continue
					}
					batch = append(batch, absSrc)
					batchIndices = append(batchIndices, i)
				}
			}
			if len(batch) > 0 {
				if _, err := MoveToRecycleBinBatch(batch); err != nil {
					fmt.Fprintf(os.Stderr,
						"    %s Recycle Bin command warning: %v; checking filesystem state.\n",
						yellow("[!]"), err,
					)
				}

				time.Sleep(300 * time.Millisecond)

				remaining := make(map[int]string, len(batchIndices))
				for i, idx := range batchIndices {
					remaining[idx] = batch[i]
				}

				deadline := time.Now().Add(3 * time.Second)
				lastStatErr := make(map[int]error, len(remaining))

				for len(remaining) > 0 && time.Now().Before(deadline) {
					if ctx.Err() != nil {
						break
					}

					for idx, absPath := range remaining {
						_, err := os.Stat(absPath)
						switch {
						case os.IsNotExist(err):
							manifest[idx].deleted = true
							nDeleted++
							delete(remaining, idx)
							delete(lastStatErr, idx)
						case err != nil:
							lastStatErr[idx] = err
						}
					}

					if len(remaining) > 0 {
						select {
						case <-ctx.Done():
						case <-time.After(200 * time.Millisecond):
						}
					}
				}

				for idx, absPath := range remaining {
					if err := lastStatErr[idx]; err != nil {
						fmt.Fprintf(os.Stderr, "    %s Delete not confirmed %s: %v\n",
							yellow("[!]"), filepath.Base(absPath), err)
					} else {
						fmt.Fprintf(os.Stderr, "    %s Delete not confirmed %s: still exists after 3 seconds\n",
							yellow("[!]"), filepath.Base(absPath))
					}

					manifest[idx].deleted = false
					nDeleteUnconfirmed++
				}
			}
		} else {
			for i := range manifest {
				r := &manifest[i]
				if r.verified && (r.action == "copy" || r.action == "rename" || r.action == "skip") {
					absSrc, err := filepath.Abs(r.srcPath)
					if err != nil {
						nDeleteUnconfirmed++
						continue
					}
					if err := os.Remove(absSrc); err != nil {
						fmt.Fprintf(os.Stderr, "    %s Delete error %s: %v\n", red("[✗]"), filepath.Base(r.srcPath), err)
						nDeleteUnconfirmed++
					} else {
						r.deleted = true
						nDeleted++
					}
				}
			}
		}

		if nDeleteUnconfirmed == 0 {
			fmt.Printf("%s Purge complete: %d files deleted.\n", green("[✓]"), nDeleted)
		} else {
			fmt.Printf("%s Partial purge: %d confirmed, %d unconfirmed.\n", yellow("[!]"), nDeleted, nDeleteUnconfirmed)
		}

		if err := writeManifest(manifestPath, manifest); err != nil {
			fmt.Fprintf(os.Stderr, "%s Post-purge manifest update failed: %v\n", yellow("[!]"), err)
		} else {
			fmt.Printf("%s Manifest updated with purge audit trail.\n", green("[✓]"))
		}

		if *softDelete {
			fmt.Println("\n  iCloud reminder:")
			fmt.Println("   Empty Windows Recycle Bin, then verify on your iPhones that photos")
			fmt.Println("   moved to 'Recently Deleted' album. Empty this album to permanently free iCloud space.")
		}

	} else if !*softDelete && !*permanentDelete {
		fmt.Println("\n  No deletions performed (-softdelete or -delete flag missing).")
		fmt.Println("  (Reminder: Empty 'Recently Deleted' album to free iCloud space).")
	}

	if nVerifFail > 0 {
		os.Exit(2)
	}

	os.Exit(0)
}
