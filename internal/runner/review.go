package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
)

type Draft struct {
	ID string `json:"id"`
	ActionRef
	Status string  `json:"status"`
	Script *string `json:"script"`
}

type draftBatch struct {
	WorkspaceID string  `json:"workspaceId"`
	RunnerID    string  `json:"runnerId"`
	Drafts      []Draft `json:"drafts"`
}

func (a *api) drafts(ctx context.Context) ([]Draft, error) {
	var batch draftBatch
	if _, err := a.post(ctx, "/drafts", a.identity.Credential, struct{}{}, &batch, 200); err != nil {
		return nil, err
	}
	if batch.WorkspaceID != a.identity.WorkspaceID || batch.RunnerID != a.identity.RunnerID || batch.Drafts == nil || len(batch.Drafts) > 16 {
		return nil, errors.New("invalid draft assignment response")
	}
	actions, ids := make(map[string]bool), make(map[string]bool)
	for _, entry := range batch.Drafts {
		if !idPattern.MatchString(entry.ID) || !idPattern.MatchString(entry.ActionID) ||
			!revisionPattern.MatchString(entry.Revision) || actions[entry.ActionID] || ids[entry.ID] {
			return nil, errors.New("invalid draft assignment identity")
		}
		switch entry.Status {
		case "pending", "approved":
			if entry.Script == nil || len(*entry.Script) > scriptLimit || strings.TrimSpace(*entry.Script) == "" ||
				strings.ContainsRune(*entry.Script, 0) {
				return nil, errors.New("invalid assigned draft bytes")
			}
		case "stale":
			if entry.Script != nil {
				return nil, errors.New("stale draft carries script bytes")
			}
		default:
			return nil, errors.New("invalid draft assignment status")
		}
		actions[entry.ActionID], ids[entry.ID] = true, true
	}
	return batch.Drafts, nil
}

type ReviewOptions struct {
	Shell          string
	Directory      string
	TimeoutSeconds int
	Import         string
}

type reviewItem struct {
	Assignment string
	Script     string
	Approval   Approval
}

func (s *State) Review(ctx context.Context, options ReviewOptions, input io.Reader, output io.Writer) error {
	record, err := s.identity()
	if err != nil {
		return err
	}
	if options.Directory == "" {
		options.Directory = filepath.Join(s.dir, "work")
		if _, err := OpenState(options.Directory, true); err != nil {
			return err
		}
	}
	return s.review(ctx, newAPI(record.Origin, record.Identity), options, input, output)
}

func (s *State) review(ctx context.Context, client *api, options ReviewOptions, input io.Reader, output io.Writer) error {
	items, baseline, err := s.reviewSnapshot(ctx, client, options)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		_, err := fmt.Fprintln(output, "No current assignments need local approval.")
		return err
	}
	effective, err := user.Current()
	if err != nil {
		return errors.New("could not identify the execution user")
	}
	var listing strings.Builder
	fmt.Fprintf(&listing, "Execution user %s (UID %d)\n", strconv.QuoteToASCII(effective.Username), os.Geteuid())
	for index, item := range items {
		approval := item.Approval
		fmt.Fprintf(&listing, "\n%d. Action %s\n   Assignment %s\n   Revision %s\n   Shell %s\n   Directory %s\n   Timeout %ds\n   Script (quoted lines)\n",
			index+1, approval.ActionID, item.Assignment, approval.Revision,
			strconv.QuoteToASCII(approval.ShellPath), strconv.QuoteToASCII(approval.Directory), approval.TimeoutSeconds)
		for _, line := range strings.SplitAfter(item.Script, "\n") {
			if line != "" {
				fmt.Fprintln(&listing, "   "+strconv.QuoteToASCII(line))
			}
		}
	}
	listing.WriteString("\nEnter action numbers separated by commas, or type all. Press Enter to cancel.\n> ")
	if _, err := io.WriteString(output, listing.String()); err != nil {
		return err
	}
	reply, err := bufio.NewReader(io.LimitReader(input, 256)).ReadString('\n')
	if err != nil && (err != io.EOF || reply != "") {
		return errors.New("no complete approval decision")
	}
	selected, err := selection(strings.TrimSpace(reply), len(items))
	if err != nil || len(selected) == 0 {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	lock, err := s.lock("approvals")
	if err != nil {
		return err
	}
	defer lock.Close()
	refreshed, current, err := s.reviewSnapshot(ctx, client, options)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(items, refreshed) || !reflect.DeepEqual(baseline, current) {
		return errors.New("drafts or local settings changed during review; review them again")
	}
	for _, i := range selected {
		item := items[i]
		copy, err := s.immutableScript(item.Approval.Digest, item.Script)
		if err != nil {
			return err
		}
		item.Approval.Script = copy
		current[item.Approval.ActionID] = item.Approval
	}
	if len(current) > 100 {
		return errors.New("an identity can have up to 100 approved actions")
	}
	if err := s.write("approvals.json", current); err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "Approved %d action(s).\n", len(selected))
	return err
}

func (s *State) reviewSnapshot(ctx context.Context, client *api, options ReviewOptions) ([]reviewItem, map[string]Approval, error) {
	drafts, err := client.drafts(ctx)
	if err != nil {
		return nil, nil, err
	}
	approvals, err := s.approvals()
	if err != nil {
		return nil, nil, err
	}
	var imported map[string]importEntry
	if options.Import != "" {
		imported, err = parseImport(options.Import)
		if err != nil {
			return nil, nil, err
		}
	}
	items := make([]reviewItem, 0, len(drafts))
	for _, draft := range drafts {
		if draft.Script == nil {
			continue
		}
		shell, dir, timeout := options.Shell, options.Directory, options.TimeoutSeconds
		content := *draft.Script
		if imported != nil {
			item, present := imported[draft.ActionID]
			if !present {
				continue
			}
			bytes, err := readScript(item.Script)
			if err != nil || item.Revision != draft.Revision || string(bytes) != content {
				return nil, nil, errors.New("imported script or revision differs from its current assignment")
			}
			shell, dir, timeout = item.Shell, item.Directory, item.Timeout
			delete(imported, draft.ActionID)
		}
		if shell == "" || timeout < 1 || timeout > 3600 {
			return nil, nil, errors.New("an explicit shell and timeout from 1 to 3600 seconds are required")
		}
		program, err := makeProgram([]byte(content), shell, dir, timeout)
		if err != nil {
			return nil, nil, err
		}
		hash := digest([]byte(content))
		approval := Approval{WorkspaceID: client.identity.WorkspaceID, ActionRef: draft.ActionRef, Digest: hash,
			Shell: shell, ShellPath: program.Shell().Path, Directory: program.Directory(), TimeoutSeconds: timeout}
		previous := approvals[draft.ActionID]
		candidate := approval
		candidate.Script = previous.Script
		if candidate == previous {
			if _, err := previous.program(client.identity.WorkspaceID, draft.ActionRef); err == nil {
				continue
			}
		}
		items = append(items, reviewItem{draft.ID, content, approval})
	}
	if len(imported) != 0 {
		return nil, nil, errors.New("the import contains an unavailable or stale assignment")
	}
	return items, approvals, nil
}

func selection(reply string, count int) ([]int, error) {
	if reply == "" {
		return nil, nil
	}
	var selected []int
	if reply == "all" {
		for i := range count {
			selected = append(selected, i)
		}
		return selected, nil
	}
	seen := make(map[int]bool)
	for _, value := range strings.Split(reply, ",") {
		index, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || index < 1 || index > count || seen[index] {
			return nil, errors.New("invalid approval selection")
		}
		seen[index] = true
		selected = append(selected, index-1)
	}
	return selected, nil
}

func (s *State) immutableScript(hash, script string) (string, error) {
	store, err := OpenState(filepath.Join(s.dir, "scripts"), true)
	if err != nil {
		return "", err
	}
	path := filepath.Join(store.dir, hash+".sh")
	if bytes, err := readScript(path); err == nil {
		if digest(bytes) != hash {
			return "", errors.New("approved script store is inconsistent")
		}
		return path, nil
	}
	file, err := os.CreateTemp(store.dir, ".script-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	_, err = io.WriteString(file, script)
	if err == nil {
		err = file.Chmod(0400)
	}
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return "", err
	}
	if err := os.Link(file.Name(), path); err != nil {
		return "", err
	}
	dir, err := os.Open(store.dir)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	return path, dir.Sync()
}
