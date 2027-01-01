package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func downloadToFileAtomic(localPath, tmpPattern string, writeFn func(*os.File) error) error {
	dir := filepath.Dir(localPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, tmpPattern)
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := writeFn(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, localPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func formatBytesPrecision(b int64, decimals int) string {
	if b < 0 {
		return "-"
	}
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
		tib = 1024 * gib
	)
	switch {
	case b >= tib:
		return fmt.Sprintf("%.*f TiB", decimals, float64(b)/float64(tib))
	case b >= gib:
		return fmt.Sprintf("%.*f GiB", decimals, float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.*f MiB", decimals, float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.*f KiB", decimals, float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func formatBytes(b int64) string {
	return formatBytesPrecision(b, 1)
}

func formatOptBytes(b *int64) string {
	if b == nil {
		return "-"
	}
	return formatBytes(*b)
}

func formatDatasetBytes(b int64) string {
	return formatBytesPrecision(b, 2)
}

func readPromptLine(r *bufio.Reader) (string, bool, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) {
			return line, line == "", nil
		}
		return "", false, err
	}
	return line, false, nil
}

func confirmAction(in io.Reader, out io.Writer, prompt string) (bool, error) {
	if _, err := fmt.Fprintf(out, "%s [y/N]: ", prompt); err != nil {
		return false, err
	}
	line, eof, err := readPromptLine(bufio.NewReader(in))
	if err != nil {
		return false, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return !eof && (answer == "y" || answer == "yes"), nil
}
