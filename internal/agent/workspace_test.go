package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceTurnLoadsRulesBeforeEditing(t *testing.T) {
	dir := t.TempDir()
	target := "docs/sub/page.txt"
	writeWorkspaceFile(t, dir, "AGENTS.md", "root rules\n")
	writeWorkspaceFile(t, dir, "docs/AGENTS.md", "parent rules\n")
	writeWorkspaceFile(t, dir, "docs/sub/AGENTS.md", "closest rules\n")
	writeWorkspaceFile(t, dir, target, "old text\n")
	writeWorkspaceFile(t, dir, ".agents/skills/proofread/SKILL.md",
		"---\nname: proofread\ndescription: >-\n  Fix a typo\n  in text.\n---\nSkill body.\n")

	editArgs := `{"path":"docs/sub/page.txt","old_text":"old","new_text":"new"}`
	done := "Done."
	steps := []struct {
		check func(completionRequest)
		reply Message
	}{
		{
			check: func(request completionRequest) {
				prompt := messageText(request.Messages[0])
				if request.Messages[0].Role != "system" || !strings.Contains(prompt, "root rules") ||
					!strings.Contains(prompt, "proofread: Fix a typo in text.") ||
					strings.Contains(prompt, "Skill body.") || strings.Contains(prompt, "closest rules") {
					t.Fatalf("unexpected system message: %s", prompt)
				}
			},
			reply: Message{Role: "assistant", ToolCalls: []ToolCall{
				testToolCall("tree", "list_tree", `{"path":"docs","depth":2}`),
				testToolCall("read", "read_file", `{"path":"docs/sub/page.txt"}`),
				testToolCall("edit", "edit_file", editArgs),
			}},
		},
		{
			check: func(request completionRequest) {
				tree, rules, rejected := request.Messages[3], request.Messages[4], request.Messages[5]
				if !strings.Contains(messageText(tree), "  sub/\n    AGENTS.md\n    page.txt\n") {
					t.Errorf("unexpected tree: %s", messageText(tree))
				}
				parent := strings.Index(messageText(rules), "parent rules")
				closest := strings.Index(messageText(rules), "closest rules")
				if parent < 0 || closest <= parent || !strings.Contains(messageText(rules), "old text") {
					t.Errorf("unexpected scoped read: %s", messageText(rules))
				}
				if !strings.Contains(messageText(rejected), "No edit made") {
					t.Errorf("first edit was not deferred: %s", messageText(rejected))
				}
				checkWorkspaceFile(t, dir, target, "old text\n")
			},
			reply: Message{Role: "assistant", ToolCalls: []ToolCall{
				testToolCall("skill", "load_skill", `{"name":"proofread"}`),
			}},
		},
		{
			check: func(request completionRequest) {
				skill := request.Messages[len(request.Messages)-1]
				if skill.ToolCallID != "skill" || !strings.Contains(messageText(skill), "Skill body.") {
					t.Errorf("unexpected skill result: %s", messageText(skill))
				}
			},
			reply: Message{Role: "assistant", ToolCalls: []ToolCall{
				testToolCall("retry", "edit_file", editArgs),
			}},
		},
		{
			check: func(request completionRequest) {
				assertMessage(t, request.Messages[len(request.Messages)-1], "tool", "retry", "Updated "+target)
				checkWorkspaceFile(t, dir, target, "new text\n")
			},
			reply: Message{Role: "assistant", Content: &done},
		},
	}

	client := NewClient("test-key")
	requests := 0
	client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var payload completionRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if requests >= len(steps) {
			t.Fatal("unexpected model request")
		}
		step := steps[requests]
		requests++
		step.check(payload)
		body, err := json.Marshal(map[string]any{"choices": []map[string]Message{{"message": step.reply}}})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})
	session := NewSession(client, openTestWorkspace(t, dir))
	if reply, err := session.RunTurn(context.Background(), "Fix the typo."); err != nil || reply != "Done." {
		t.Fatalf("turn = %q, %v", reply, err)
	}
}

func TestWorkspaceRejectsEscapesAndAmbiguousEdits(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "workspace")
	writeWorkspaceFile(t, parent, "outside.txt", "outside")
	writeWorkspaceFile(t, dir, "inside.txt", "aaa")
	workspace := openTestWorkspace(t, dir)

	for _, path := range []string{"../outside.txt", filepath.Join(parent, "outside.txt")} {
		if _, _, err := workspace.readText(path); err == nil {
			t.Errorf("outside path was readable: %s", path)
		}
	}
	if err := workspace.replaceText("inside.txt", "aa", "b"); err == nil {
		t.Error("overlapping matches were accepted")
	}
	if err := workspace.replaceText("inside.txt", "missing", "b"); err == nil {
		t.Error("missing match was accepted")
	}
	checkWorkspaceFile(t, dir, "inside.txt", "aaa")

	t.Run("symlink", func(t *testing.T) {
		if err := os.Symlink("../outside.txt", filepath.Join(dir, "link.txt")); err != nil {
			t.Skipf("cannot create symlink: %v", err)
		}
		if _, _, err := workspace.readText("link.txt"); err == nil {
			t.Error("symlink was readable")
		}
		if err := workspace.replaceText("link.txt", "outside", "changed"); err == nil {
			t.Error("symlink was editable")
		}
		checkWorkspaceFile(t, parent, "outside.txt", "outside")
	})
}

func testToolCall(id, name, args string) ToolCall {
	call := ToolCall{ID: id, Type: "function"}
	call.Function.Name, call.Function.Arguments = name, args
	return call
}

func messageText(message Message) string {
	if message.Content == nil {
		return ""
	}
	return *message.Content
}

func writeWorkspaceFile(t *testing.T, dir, name, text string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0644); err != nil {
		t.Fatal(err)
	}
}

func checkWorkspaceFile(t *testing.T, dir, name, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || string(data) != want {
		t.Fatalf("%s = %q, %v; want %q", name, data, err, want)
	}
}

func openTestWorkspace(t *testing.T, dir string) *Workspace {
	t.Helper()
	workspace, err := OpenWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workspace.Close() })
	return workspace
}
