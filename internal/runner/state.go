package runner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/petermukha/commandsmanager-runner/execution"
)

const (
	stateLimit   = 64 * 1024 * 1024
	scriptLimit  = 32 * 1024
	outputLimit  = 256 * 1024
	historyLimit = 20
)

type State struct{ dir string }

func OpenState(path string, create bool) (*State, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("state directory must be absolute")
	}
	if create {
		if err := os.MkdirAll(path, 0700); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || !owned(info) {
		return nil, errors.New("state directory must belong to this user and have mode 0700")
	}
	return &State{path}, nil
}

func owned(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}

func openPrivate(path string, flags int) (*os.File, error) {
	fd, err := syscall.Open(path, flags|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || !owned(info) {
		file.Close()
		return nil, errors.New("state files must be owned regular files with mode 0600")
	}
	return file, nil
}

func (s *State) lock(name string) (*os.File, error) {
	file, err := openPrivate(filepath.Join(s.dir, name+".lock"), syscall.O_RDWR|syscall.O_CREAT)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, errors.New("state is locked by another process")
	}
	return file, nil
}

func (s *State) read(name string, output any) error {
	file, err := openPrivate(filepath.Join(s.dir, name), syscall.O_RDONLY)
	if err != nil {
		return err
	}
	defer file.Close()
	return decode(file, stateLimit, output)
}

func (s *State) write(name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil || len(data) > stateLimit {
		return errors.New("state exceeds the supported size")
	}
	file, err := os.CreateTemp(s.dir, ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(s.dir, name)); err != nil {
		return err
	}
	directory, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func (s *State) Enroll(ctx context.Context, origin string, dev bool, input io.Reader) (Identity, error) {
	lock, err := s.lock("journal")
	if err != nil {
		return Identity{}, err
	}
	defer lock.Close()
	for _, name := range []string{"identity.json", "journal.json", "approvals.json"} {
		if _, err := os.Lstat(filepath.Join(s.dir, name)); !errors.Is(err, os.ErrNotExist) {
			return Identity{}, errors.New("use a new state directory for enrollment")
		}
	}
	origin, err = normalizeOrigin(origin, dev)
	if err != nil {
		return Identity{}, err
	}
	buffer, err := io.ReadAll(io.LimitReader(input, 71))
	if err != nil {
		return Identity{}, errors.New("could not read enrollment credential")
	}
	code := strings.TrimSuffix(string(buffer), "\n")
	if !enrollmentPattern.MatchString(code) {
		return Identity{}, errors.New("invalid enrollment credential")
	}
	identity, err := newAPI(origin, Identity{}).enroll(ctx, code)
	if err != nil {
		return Identity{}, err
	}
	if err := s.write("journal.json", newJournal(identity)); err != nil {
		return Identity{}, err
	}
	if err := s.write("identity.json", enrollment{identity, origin, dev}); err != nil {
		return Identity{}, err
	}
	// The CLI can show the enrollment binding without the bearer.
	identity.Credential = ""
	return identity, nil
}

func (s *State) identity() (enrollment, error) {
	var record enrollment
	err := s.read("identity.json", &record)
	if err != nil {
		return record, err
	}
	origin, err := normalizeOrigin(record.Origin, record.Dev)
	if err != nil || origin != record.Origin || !idPattern.MatchString(record.RunnerID) ||
		!idPattern.MatchString(record.WorkspaceID) || !bearerPattern.MatchString(record.Credential) {
		return enrollment{}, errors.New("invalid enrollment file")
	}
	return record, nil
}

type Approval struct {
	WorkspaceID string `json:"workspaceId"`
	ActionRef
	Script         string `json:"script"`
	Digest         string `json:"digest"`
	Shell          string `json:"shell"`
	ShellPath      string `json:"shellPath"`
	Directory      string `json:"directory"`
	TimeoutSeconds int    `json:"timeoutSeconds"`
}

func (s *State) Approve(ref ActionRef, script, shell, directory string, seconds int) (Approval, error) {
	lock, err := s.lock("approvals")
	if err != nil {
		return Approval{}, err
	}
	defer lock.Close()
	record, err := s.identity()
	if err != nil {
		return Approval{}, err
	}
	if !idPattern.MatchString(ref.ActionID) || !revisionPattern.MatchString(ref.Revision) ||
		!filepath.IsAbs(script) || shell == "" || seconds < 1 || seconds > 3600 {
		return Approval{}, errors.New("provide exact action IDs, an absolute script, explicit shell and a timeout from 1 to 3600 seconds")
	}
	bytes, err := readScript(script)
	if err != nil {
		return Approval{}, err
	}
	program, err := makeProgram(bytes, shell, directory, seconds)
	if err != nil {
		return Approval{}, err
	}
	approval := Approval{record.WorkspaceID, ref, script, digest(bytes), shell, program.Shell().Path, program.Directory(), seconds}
	approvals, err := s.approvals()
	if err != nil {
		return Approval{}, err
	}
	if _, exists := approvals[ref.ActionID]; !exists && len(approvals) >= 100 {
		return Approval{}, errors.New("an identity can have up to 100 approved actions")
	}
	approvals[ref.ActionID] = approval
	return approval, s.write("approvals.json", approvals)
}

func (s *State) Revoke(action string) error {
	lock, err := s.lock("approvals")
	if err != nil {
		return err
	}
	defer lock.Close()
	approvals, err := s.approvals()
	if err != nil {
		return err
	}
	if _, exists := approvals[action]; !exists {
		return errors.New("action is not in the local allowlist")
	}
	delete(approvals, action)
	return s.write("approvals.json", approvals)
}

func (s *State) approvals() (map[string]Approval, error) {
	approvals := make(map[string]Approval)
	if err := s.read("approvals.json", &approvals); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if approvals == nil || len(approvals) > 100 {
		return nil, errors.New("invalid allowlist")
	}
	return approvals, nil
}

func (s *State) Actions() ([]Approval, error) {
	approvals, err := s.approvals()
	if err != nil {
		return nil, err
	}
	list := make([]Approval, 0, len(approvals))
	for _, approval := range approvals {
		list = append(list, approval)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ActionID < list[j].ActionID })
	return list, nil
}

func (a Approval) program(workspace string, ref ActionRef) (execution.Program, error) {
	if a.WorkspaceID != workspace || a.ActionRef != ref || a.Shell == "" || a.TimeoutSeconds < 1 || a.TimeoutSeconds > 3600 ||
		!idPattern.MatchString(ref.ActionID) || !revisionPattern.MatchString(ref.Revision) {
		return execution.Program{}, errors.New("action is not approved on this host")
	}
	bytes, err := readScript(a.Script)
	if err != nil || digest(bytes) != a.Digest {
		return execution.Program{}, errors.New("approved script is unavailable or changed")
	}
	program, err := makeProgram(bytes, a.Shell, a.Directory, a.TimeoutSeconds)
	if err != nil || program.Directory() != a.Directory || program.Shell().Path != a.ShellPath {
		return execution.Program{}, errors.New("approved execution settings changed")
	}
	return program, nil
}

func makeProgram(script []byte, shell, directory string, seconds int) (execution.Program, error) {
	return execution.Prepare(execution.Options{Script: string(script), Shell: shell, Directory: directory,
		Timeout: time.Duration(seconds) * time.Second, OutputLimit: outputLimit,
		Environment: []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8"}})
}

func readScript(path string) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("could not open local script")
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("script must be a regular file")
	}
	bytes, err := io.ReadAll(io.LimitReader(file, scriptLimit+1))
	if err != nil || len(bytes) > scriptLimit {
		return nil, errors.New("could not read script within the 32 KiB limit")
	}
	return bytes, nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func newLease() string {
	var bytes [16]byte
	rand.Read(bytes[:])
	return hex.EncodeToString(bytes[:])
}
