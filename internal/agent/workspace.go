package agent

import (
	"crypto/rand"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	maxFileBytes   = 256 * 1024
	maxTreeEntries = 300
	maxTreeDepth   = 6
)

type Workspace struct {
	root *os.Root
}

func OpenWorkspace(path string) (*Workspace, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("open workspace: %w", err)
	}
	return &Workspace{root: root}, nil
}

func (w *Workspace) Close() error {
	return w.root.Close()
}

func (w *Workspace) localInfo(name string) (string, fs.FileInfo, error) {
	if !filepath.IsLocal(name) {
		return "", nil, fmt.Errorf("path must be relative to the workspace: %q", name)
	}
	name = filepath.Clean(name)
	current := "."
	var info fs.FileInfo
	for part := range strings.SplitSeq(name, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		entry, err := w.root.Lstat(current)
		if err != nil {
			return "", nil, err
		}
		if entry.Mode()&fs.ModeSymlink != 0 {
			return "", nil, fmt.Errorf("symbolic links are not followed: %s", current)
		}
		info = entry
	}
	return name, info, nil
}

func (w *Workspace) openRegular(name string) (*os.File, fs.FileInfo, error) {
	name, info, err := w.localInfo(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("not a regular file: %s", name)
	}
	file, err := w.root.Open(name)
	if err != nil {
		return nil, nil, err
	}
	// to check if the file did not change during the opening
	info, err = file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, nil, fmt.Errorf("not a regular file: %s", name)
	}
	return file, info, nil
}

func (w *Workspace) readText(name string) (string, fs.FileInfo, error) {
	file, info, err := w.openRegular(name)
	if err != nil {
		return "", nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err != nil {
		return "", nil, err
	}
	if len(data) > maxFileBytes {
		return "", nil, fmt.Errorf("file exceeds %d bytes: %s", maxFileBytes, name)
	}
	text := string(data)
	if !utf8.ValidString(text) || strings.ContainsRune(text, '\x00') {
		return "", nil, fmt.Errorf("not a UTF-8 text file: %s", name)
	}
	return text, info, nil
}

func (w *Workspace) replaceText(name, oldText, newText string) error {
	if oldText == "" {
		return fmt.Errorf("old_text must not be empty")
	}
	text, info, err := w.readText(name)
	if err != nil {
		return err
	}
	start := strings.Index(text, oldText)
	if start < 0 {
		return fmt.Errorf("old_text was not found in %s", name)
	}
	if strings.Contains(text[start+1:], oldText) {
		return fmt.Errorf("old_text matches more than once in %s", name)
	}
	if oldText == newText {
		return nil
	}
	replacement := text[:start] + newText + text[start+len(oldText):]
	if len(replacement) > maxFileBytes || strings.ContainsRune(replacement, '\x00') {
		return fmt.Errorf("edited file must be UTF-8 text up to %d bytes: %s", maxFileBytes, name)
	}

	temp := filepath.Join(filepath.Dir(name), ".agent-edit-"+rand.Text())
	file, err := w.root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer w.root.Remove(temp)
	defer file.Close()
	if _, err := io.WriteString(file, replacement); err != nil {
		return err
	}
	if err := file.Chmod(info.Mode().Perm()); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}

	current, currentInfo, err := w.readText(name)
	if err != nil {
		return err
	}
	if current != text || !os.SameFile(info, currentInfo) || info.Mode() != currentInfo.Mode() {
		return fmt.Errorf("file changed while editing; read it again: %s", name)
	}
	return w.root.Rename(temp, name)
}

func (w *Workspace) listTree(name string, depth int) (string, error) {
	name, info, err := w.localInfo(name)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not a directory: %s", name)
	}
	var result strings.Builder
	fmt.Fprintln(&result, filepath.ToSlash(name)+"/")
	budget := maxTreeEntries
	if err := w.appendTree(&result, name, 1, depth, &budget); err != nil {
		return "", err
	}
	if budget == 0 {
		fmt.Fprintf(&result, "(output limited to %d entries)\n", maxTreeEntries)
	}
	return result.String(), nil
}

func (w *Workspace) appendTree(result *strings.Builder, dir string, level, depth int, budget *int) error {
	if level > depth || *budget == 0 {
		return nil
	}
	entries, err := fs.ReadDir(w.root.FS(), filepath.ToSlash(dir))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if *budget == 0 {
			break
		}
		*budget = *budget - 1
		label := entry.Name()
		switch {
		case entry.Type()&fs.ModeSymlink != 0:
			label += " [symlink]"
		case entry.IsDir():
			label += "/"
		}
		fmt.Fprintln(result, strings.Repeat("  ", level)+label)
		if entry.IsDir() {
			if err := w.appendTree(result, filepath.Join(dir, entry.Name()), level+1, depth, budget); err != nil {
				return err
			}
		}
	}
	return nil
}
