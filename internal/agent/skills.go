package agent

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const skillsDir = ".agents/skills"

var skillNamePattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

type skillMetadata struct {
	Name          string `yaml:"name"`
	Description   string `yaml:"description"`
	Compatibility string `yaml:"compatibility"`
}

func validSkillName(name string) bool {
	return len(name) <= 64 && skillNamePattern.MatchString(name)
}

func (w *Workspace) listSkills() ([]skillMetadata, error) {
	dir, info, err := w.localInfo(skillsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("not a skill directory: %s", skillsDir)
	}
	entries, err := fs.ReadDir(w.root.FS(), filepath.ToSlash(dir))
	if err != nil {
		return nil, err
	}
	var skills []skillMetadata
	for _, entry := range entries {
		if !entry.IsDir() || !validSkillName(entry.Name()) {
			continue
		}
		metadata, _, err := w.readSkill(entry.Name(), false)
		if err == nil {
			skills = append(skills, metadata)
		}
	}
	return skills, nil
}

func (w *Workspace) readSkill(name string, includeBody bool) (skillMetadata, string, error) {
	path := filepath.Join(skillsDir, name, "SKILL.md")
	file, _, err := w.openRegular(path)
	if err != nil {
		return skillMetadata{}, "", err
	}
	defer file.Close()

	limited := &io.LimitedReader{R: file, N: maxFileBytes + 1}
	reader := bufio.NewReader(limited)
	metadata, err := readSkillMetadata(reader, name)
	if err != nil {
		return skillMetadata{}, "", fmt.Errorf("%s: %w", path, err)
	}
	if !includeBody {
		return metadata, "", nil
	}

	body, err := io.ReadAll(reader)
	if err != nil {
		return skillMetadata{}, "", err
	}
	if limited.N == 0 {
		return skillMetadata{}, "", fmt.Errorf("skill file exceeds %d bytes: %s", maxFileBytes, path)
	}
	if !utf8.Valid(body) || strings.ContainsRune(string(body), '\x00') {
		return skillMetadata{}, "", fmt.Errorf("not a UTF-8 skill file: %s", path)
	}
	return metadata, string(body), nil
}

func readSkillMetadata(reader *bufio.Reader, name string) (skillMetadata, error) {
	first, err := reader.ReadString('\n')
	if err != nil || strings.TrimRight(strings.TrimPrefix(first, "\ufeff"), " \t\r\n") != "---" {
		return skillMetadata{}, fmt.Errorf("expected YAML frontmatter")
	}
	var header strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return skillMetadata{}, err
		}
		if strings.TrimRight(line, " \t\r\n") == "---" {
			break
		}
		if err == io.EOF {
			return skillMetadata{}, fmt.Errorf("unterminated YAML frontmatter")
		}
		header.WriteString(line)
	}
	var metadata skillMetadata
	if err := yaml.Unmarshal([]byte(header.String()), &metadata); err != nil {
		return skillMetadata{}, err
	}
	if !validSkillName(metadata.Name) || metadata.Name != name {
		return skillMetadata{}, fmt.Errorf("skill name must be valid and match its directory %q", name)
	}
	metadata.Description = strings.TrimSpace(metadata.Description)
	if metadata.Description == "" || utf8.RuneCountInString(metadata.Description) > 1024 {
		return skillMetadata{}, fmt.Errorf("skill description must be 1 to 1024 characters")
	}
	if utf8.RuneCountInString(metadata.Compatibility) > 500 {
		return skillMetadata{}, fmt.Errorf("skill compatibility must be at most 500 characters")
	}
	return metadata, nil
}
