//go:build linux || darwin

package worktree

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"zsh-pro/core/util"
)

const (
	stateFileName                     = "worktree.json"
	mutationJournalName               = "worktree-operation"
	maxMutationJournalBytes           = 2048
	stateLockFileName                 = "worktree.lock"
	stateForensicFileName             = "events.jsonl"
	stateRecoveredPersistenceFileName = "recovered-persistence"
	stateRecoveredPersistencePayload  = "ZPWT recovered-persistence v1\n"
	stateTemporaryPrefix              = ".worktree-state-"
	stateLockRetryInterval            = 5 * time.Millisecond
	maxStateForensicFileBytes         = 64 * 1024
)

var (
	ErrStateStoreClosed         = errors.New("worktree state store is closed")
	ErrStateStoreAuthentication = errors.New("worktree state store authentication failed")
	ErrStateStoreCorrupt        = errors.New("worktree state generation is invalid")
)

type stateRootMetadata struct {
	isDir bool
	mode  os.FileMode
	uid   uint32
	dev   uint64
	ino   uint64
}

type stateStoreFaults struct {
	write                 func(int, []byte) (int, error)
	fileSync              func(int) error
	rename                func(int, string, int, string) error
	dirSync               func(int) error
	forensicAppend        func(int, []byte) (int, error)
	beforeLockAcquisition func()
	beforeRename          func() error
	afterRename           func() error
	afterDirSync          func() error
	beforeJournal         func() error
	beforeJournalClear    func() error
	afterJournalUnlink    func() error
	afterMutationComplete func() error
}

// StateStore owns a duplicate of one authenticated private runtime-root
// descriptor. All mutable authority is addressed relative to that descriptor.
type StateStore struct {
	lifecycle chan struct{}
	root      *os.File
	identity  stateRootMetadata
	closed    bool

	faults stateStoreFaults
}

// OpenStateStore walks an absolute path without following symlinks, authenticates
// the resulting directory descriptor, and transfers ownership to the Store.
func OpenStateStore(path string) (*StateStore, error) {
	root, err := openStateRootNoFollow(path)
	if err != nil {
		return nil, err
	}
	store, err := newStateStoreOwnedRoot(root)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return store, nil
}

// NewStateStoreFromAuthenticatedRoot duplicates and re-authenticates rootFD.
// It never performs pathname access and never takes ownership of rootFD.
func NewStateStoreFromAuthenticatedRoot(rootFD *os.File) (*StateStore, error) {
	if rootFD == nil {
		return nil, fmt.Errorf("%w: missing root descriptor", ErrStateStoreAuthentication)
	}
	duplicateFD, err := syscall.Dup(int(rootFD.Fd()))
	if err != nil {
		return nil, fmt.Errorf("duplicate state root: %w", err)
	}
	syscall.CloseOnExec(duplicateFD)
	duplicate := os.NewFile(uintptr(duplicateFD), "zsh-pro worktree state root")
	if duplicate == nil {
		_ = syscall.Close(duplicateFD)
		return nil, fmt.Errorf("%w: retain duplicate root descriptor", ErrStateStoreAuthentication)
	}
	store, err := newStateStoreOwnedRoot(duplicate)
	if err != nil {
		_ = duplicate.Close()
		return nil, err
	}
	return store, nil
}

func newStateStoreOwnedRoot(root *os.File) (*StateStore, error) {
	metadata, err := authenticateStateRoot(root)
	if err != nil {
		return nil, err
	}
	return &StateStore{root: root, identity: metadata, lifecycle: make(chan struct{}, 1)}, nil
}

// Close releases the Store-owned descriptor exactly once. It never closes a
// descriptor supplied to NewStateStoreFromAuthenticatedRoot.
func (s *StateStore) Close() error {
	if s == nil || s.lifecycle == nil {
		return nil
	}
	s.lifecycle <- struct{}{}
	defer func() { <-s.lifecycle }()
	if s.closed {
		return nil
	}
	s.closed = true
	root := s.root
	s.root = nil
	if root == nil {
		return nil
	}
	return root.Close()
}

func (s *StateStore) Read(ctx context.Context) (State, error) {
	var result State
	err := s.withTransaction(ctx, true, func(state *State) error {
		result = cloneState(*state)
		return nil
	})
	return result, err
}

// WithTransaction serializes one descriptor-relative state transaction.
func (s *StateStore) WithTransaction(ctx context.Context, mutate func(*State) error) error {
	return s.withTransaction(ctx, false, mutate)
}

func (s *StateStore) withTransaction(ctx context.Context, readOnly bool, mutate func(*State) error) error {
	if mutate == nil {
		return errors.New("state transaction requires a callback")
	}
	return s.withStateLock(ctx, func(lock *os.File) error {
		state, previous, pending, err := s.loadTransaction(lock)
		if err != nil {
			return err
		}
		journal, err := s.openMutationJournal()
		if err != nil {
			return err
		}
		if journal != nil {
			_ = journal.Close()
			if readOnly {
				return mutate(&state)
			}
			return ErrRecoveryRequired
		}
		if err := mutate(&state); err != nil {
			return err
		}
		return s.installTransaction(ctx, lock, state, previous, pending, nil)
	})
}

func (s *StateStore) withStateLock(ctx context.Context, run func(*os.File) error) error {
	if s == nil || s.lifecycle == nil {
		return ErrStateStoreClosed
	}
	if ctx == nil {
		return errors.New("state transaction requires a context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case s.lifecycle <- struct{}{}:
	}
	defer func() { <-s.lifecycle }()
	if s.closed || s.root == nil {
		return ErrStateStoreClosed
	}
	if err := s.authenticateRoot(); err != nil {
		return err
	}
	lock, err := s.openLock()
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if s.faults.beforeLockAcquisition != nil {
		s.faults.beforeLockAcquisition()
	}
	if err := acquireStateLock(ctx, int(lock.Fd())); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()
	if err := s.authenticateLockBinding(lock); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.authenticateRoot(); err != nil {
		return err
	}

	return run(lock)
}

func (s *StateStore) loadTransaction(lock *os.File) (State, []byte, bool, error) {
	state, previous, err := s.readCanonical()
	if err != nil {
		return State{}, nil, false, err
	}
	pending, err := s.hasRecoveredPersistenceMarker(lock)
	if err != nil {
		return State{}, nil, false, err
	}
	if pending {
		projectRecoveredPersistence(&state)
	}
	return state, previous, pending, nil
}

type canonicalInstall struct {
	renamed         bool
	directorySynced bool
}

func (s *StateStore) installTransaction(ctx context.Context, lock *os.File, state State, previous []byte, pending bool, install *canonicalInstall) error {
	recoveredPersistenceProjected := pending && projectRecoveredPersistence(&state)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.authenticateRoot(); err != nil {
		return err
	}
	if err := s.authenticateLockBinding(lock); err != nil {
		return err
	}
	next, err := MarshalState(state)
	if err != nil {
		return err
	}
	canonicalChanged := !bytes.Equal(previous, next)
	if !canonicalChanged && !recoveredPersistenceProjected {
		if err := s.authenticateLockBinding(lock); err != nil {
			return err
		}
		return s.authenticateRoot()
	}
	if canonicalChanged {
		if err := s.replaceCanonicalObserved(next, install); err != nil {
			return err
		}
		if err := s.authenticateRoot(); err != nil {
			return err
		}
	}
	if recoveredPersistenceProjected {
		if err := s.clearRecoveredPersistenceMarker(lock); err != nil {
			return err
		}
	}
	if !canonicalChanged {
		return nil
	}
	if err := s.appendForensic(state); err != nil {
		if markerErr := s.writeRecoveredPersistenceMarker(lock); markerErr != nil {
			return fmt.Errorf("persist recovered persistence evidence: %w", markerErr)
		}
	}
	return nil
}

func openStateRootNoFollow(path string) (*os.File, error) {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) || clean == string(filepath.Separator) {
		return nil, fmt.Errorf("%w: root must be a non-root absolute path", ErrStateStoreAuthentication)
	}
	clean, err := util.TraversalPath(clean)
	if err != nil {
		return nil, err
	}
	fd, err := syscall.Open(string(filepath.Separator), syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open state root anchor: %w", err)
	}
	for _, part := range strings.Split(strings.TrimPrefix(clean, string(filepath.Separator)), string(filepath.Separator)) {
		if part == "" || part == "." || part == ".." {
			_ = syscall.Close(fd)
			return nil, fmt.Errorf("%w: invalid root path component", ErrStateStoreAuthentication)
		}
		next, openErr := stateOpenat(fd, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
		closeErr := syscall.Close(fd)
		if openErr != nil {
			return nil, fmt.Errorf("%w: open root component: %v", ErrStateStoreAuthentication, openErr)
		}
		if closeErr != nil {
			_ = syscall.Close(next)
			return nil, fmt.Errorf("close state root parent: %w", closeErr)
		}
		fd = next
	}
	root := os.NewFile(uintptr(fd), "zsh-pro worktree state root")
	if root == nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("%w: retain root descriptor", ErrStateStoreAuthentication)
	}
	return root, nil
}

func authenticateStateRoot(root *os.File) (stateRootMetadata, error) {
	if root == nil {
		return stateRootMetadata{}, fmt.Errorf("%w: missing descriptor", ErrStateStoreAuthentication)
	}
	var stat syscall.Stat_t
	if err := syscall.Fstat(int(root.Fd()), &stat); err != nil {
		return stateRootMetadata{}, fmt.Errorf("%w: stat root: %v", ErrStateStoreAuthentication, err)
	}
	metadata := stateRootMetadata{
		isDir: stat.Mode&syscall.S_IFMT == syscall.S_IFDIR,
		mode:  os.FileMode(stat.Mode & 0o777),
		uid:   stat.Uid,
		dev:   uint64(stat.Dev),
		ino:   stat.Ino,
	}
	if err := validateStateRootMetadata(metadata); err != nil {
		return stateRootMetadata{}, err
	}
	return metadata, nil
}

func validateStateRootMetadata(metadata stateRootMetadata) error {
	if !metadata.isDir || metadata.mode.Perm() != 0o700 || metadata.uid != uint32(os.Geteuid()) {
		return fmt.Errorf("%w: root must be an owner-only directory", ErrStateStoreAuthentication)
	}
	return nil
}

func (s *StateStore) authenticateRoot() error {
	current, err := authenticateStateRoot(s.root)
	if err != nil {
		return err
	}
	if current.dev != s.identity.dev || current.ino != s.identity.ino {
		return fmt.Errorf("%w: root descriptor identity changed", ErrStateStoreAuthentication)
	}
	return nil
}

func (s *StateStore) openLock() (*os.File, error) {
	rootFD := int(s.root.Fd())
	fd, err := stateOpenat(rootFD, stateLockFileName, syscall.O_RDWR|syscall.O_CREAT|syscall.O_EXCL|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600)
	created := err == nil
	if errors.Is(err, syscall.EEXIST) {
		fd, err = stateOpenat(rootFD, stateLockFileName, syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	}
	if err != nil {
		return nil, fmt.Errorf("open state lock: %w", err)
	}
	if created {
		if err := syscall.Fchmod(fd, 0o600); err != nil {
			_ = syscall.Close(fd)
			return nil, fmt.Errorf("chmod state lock: %w", err)
		}
	}
	if err := authenticateStateFile(fd, 0o600); err != nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("authenticate state lock: %w", err)
	}
	file := os.NewFile(uintptr(fd), stateLockFileName)
	if file == nil {
		_ = syscall.Close(fd)
		return nil, errors.New("retain state lock descriptor")
	}
	return file, nil
}

func (s *StateStore) authenticateLockBinding(lock *os.File) error {
	if lock == nil {
		return fmt.Errorf("%w: missing state lock", ErrStateStoreAuthentication)
	}
	currentFD, err := stateOpenat(int(s.root.Fd()), stateLockFileName, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("%w: reopen state lock binding", ErrStateStoreAuthentication)
	}
	defer func() { _ = syscall.Close(currentFD) }()
	if err := authenticateStateFile(currentFD, 0o600); err != nil {
		return fmt.Errorf("%w: current state lock", ErrStateStoreAuthentication)
	}
	var held syscall.Stat_t
	var current syscall.Stat_t
	if err := syscall.Fstat(int(lock.Fd()), &held); err != nil {
		return fmt.Errorf("%w: stat held state lock", ErrStateStoreAuthentication)
	}
	if err := syscall.Fstat(currentFD, &current); err != nil {
		return fmt.Errorf("%w: stat current state lock", ErrStateStoreAuthentication)
	}
	if held.Dev != current.Dev || held.Ino != current.Ino {
		return fmt.Errorf("%w: state lock binding changed", ErrStateStoreAuthentication)
	}
	return nil
}

func (s *StateStore) authenticateWriteAuthority(lock *os.File) error {
	if err := s.authenticateRoot(); err != nil {
		return err
	}
	return s.authenticateLockBinding(lock)
}

func (s *StateStore) openRecoveredPersistenceMarker(flags int) (*os.File, bool, error) {
	fd, err := stateOpenat(
		int(s.root.Fd()),
		stateRecoveredPersistenceFileName,
		flags|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK,
		0,
	)
	if errors.Is(err, syscall.ENOENT) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open recovered persistence evidence: %w", err)
	}
	file := os.NewFile(uintptr(fd), stateRecoveredPersistenceFileName)
	if file == nil {
		_ = syscall.Close(fd)
		return nil, false, errors.New("retain recovered persistence evidence")
	}
	if err := authenticateStateFile(fd, 0o600); err != nil {
		_ = file.Close()
		return nil, false, fmt.Errorf("%w: recovered persistence evidence identity", ErrStateStoreCorrupt)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, false, fmt.Errorf("stat recovered persistence evidence: %w", err)
	}
	if info.Size() != int64(len(stateRecoveredPersistencePayload)) {
		_ = file.Close()
		return nil, false, fmt.Errorf("%w: recovered persistence evidence size", ErrStateStoreCorrupt)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, false, fmt.Errorf("seek recovered persistence evidence: %w", err)
	}
	payload, err := io.ReadAll(io.LimitReader(file, int64(len(stateRecoveredPersistencePayload)+1)))
	if err != nil {
		_ = file.Close()
		return nil, false, fmt.Errorf("read recovered persistence evidence: %w", err)
	}
	if !bytes.Equal(payload, []byte(stateRecoveredPersistencePayload)) {
		_ = file.Close()
		return nil, false, fmt.Errorf("%w: recovered persistence evidence protocol", ErrStateStoreCorrupt)
	}
	return file, true, nil
}

func (s *StateStore) hasRecoveredPersistenceMarker(lock *os.File) (bool, error) {
	if err := s.authenticateWriteAuthority(lock); err != nil {
		return false, err
	}
	marker, present, err := s.openRecoveredPersistenceMarker(syscall.O_RDONLY)
	if marker != nil {
		_ = marker.Close()
	}
	return present, err
}

func (s *StateStore) writeRecoveredPersistenceMarker(lock *os.File) (returnErr error) {
	if err := s.authenticateWriteAuthority(lock); err != nil {
		return err
	}
	rootFD := int(s.root.Fd())
	fd, err := stateOpenat(
		rootFD,
		stateRecoveredPersistenceFileName,
		syscall.O_RDWR|syscall.O_CREAT|syscall.O_EXCL|syscall.O_CLOEXEC|syscall.O_NOFOLLOW,
		0o600,
	)
	if errors.Is(err, syscall.EEXIST) {
		marker, present, openErr := s.openRecoveredPersistenceMarker(syscall.O_RDWR)
		if openErr != nil {
			return openErr
		}
		if !present || marker == nil {
			return fmt.Errorf("%w: recovered persistence evidence disappeared", ErrStateStoreCorrupt)
		}
		defer func() { _ = marker.Close() }()
		if err := s.syncFile(int(marker.Fd())); err != nil {
			return fmt.Errorf("sync recovered persistence evidence: %w", err)
		}
		if err := s.authenticateWriteAuthority(lock); err != nil {
			return err
		}
		return s.syncDirectory(rootFD)
	}
	if err != nil {
		return fmt.Errorf("create recovered persistence evidence: %w", err)
	}
	markerReady := false
	defer func() {
		if fd >= 0 {
			_ = syscall.Close(fd)
		}
		if !markerReady {
			_ = stateUnlinkat(rootFD, stateRecoveredPersistenceFileName, 0)
		}
	}()
	if err := syscall.Fchmod(fd, 0o600); err != nil {
		return fmt.Errorf("chmod recovered persistence evidence: %w", err)
	}
	if err := authenticateStateFile(fd, 0o600); err != nil {
		return fmt.Errorf("%w: recovered persistence evidence identity", ErrStateStoreCorrupt)
	}
	if err := s.writeAll(fd, []byte(stateRecoveredPersistencePayload)); err != nil {
		return fmt.Errorf("write recovered persistence evidence: %w", err)
	}
	if err := s.syncFile(fd); err != nil {
		return fmt.Errorf("sync recovered persistence evidence: %w", err)
	}
	if err := syscall.Close(fd); err != nil {
		fd = -1
		return fmt.Errorf("close recovered persistence evidence: %w", err)
	}
	fd = -1
	markerReady = true
	if err := s.authenticateWriteAuthority(lock); err != nil {
		return err
	}
	if err := s.syncDirectory(rootFD); err != nil {
		return fmt.Errorf("sync recovered persistence evidence directory: %w", err)
	}
	return nil
}

func (s *StateStore) clearRecoveredPersistenceMarker(lock *os.File) error {
	if err := s.authenticateWriteAuthority(lock); err != nil {
		return err
	}
	held, present, err := s.openRecoveredPersistenceMarker(syscall.O_RDONLY)
	if err != nil {
		return err
	}
	if !present || held == nil {
		return fmt.Errorf("%w: recovered persistence evidence disappeared", ErrStateStoreCorrupt)
	}
	defer func() { _ = held.Close() }()
	heldInfo, err := held.Stat()
	if err != nil {
		return fmt.Errorf("stat recovered persistence evidence: %w", err)
	}
	if err := s.authenticateWriteAuthority(lock); err != nil {
		return err
	}
	current, present, err := s.openRecoveredPersistenceMarker(syscall.O_RDONLY)
	if err != nil {
		return err
	}
	if !present || current == nil {
		return fmt.Errorf("%w: recovered persistence evidence disappeared", ErrStateStoreCorrupt)
	}
	currentInfo, statErr := current.Stat()
	closeErr := current.Close()
	if statErr != nil {
		return fmt.Errorf("stat current recovered persistence evidence: %w", statErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close current recovered persistence evidence: %w", closeErr)
	}
	if !os.SameFile(heldInfo, currentInfo) {
		return fmt.Errorf("%w: recovered persistence evidence binding changed", ErrStateStoreAuthentication)
	}
	if err := stateUnlinkat(int(s.root.Fd()), stateRecoveredPersistenceFileName, 0); err != nil {
		return fmt.Errorf("remove recovered persistence evidence: %w", err)
	}
	if err := s.syncDirectory(int(s.root.Fd())); err != nil {
		return fmt.Errorf("sync recovered persistence evidence directory: %w", err)
	}
	return nil
}

func projectRecoveredPersistence(state *State) bool {
	if state == nil {
		return false
	}
	projected := false
	for shellID, shell := range state.Shells {
		if shell.RetiredRevision != 0 {
			continue
		}
		shell.LastRecoveredError = RecoveredPersistence
		state.Shells[shellID] = shell
		projected = true
	}
	return projected
}

func acquireStateLock(ctx context.Context, fd int) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			return fmt.Errorf("lock worktree state: %w", err)
		}
		timer := time.NewTimer(stateLockRetryInterval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *StateStore) readCanonical() (State, []byte, error) {
	fd, err := stateOpenat(int(s.root.Fd()), stateFileName, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ENOENT) {
		state := State{SchemaVersion: StateSchemaVersion}
		canonical, marshalErr := MarshalState(state)
		return state, canonical, marshalErr
	}
	if err != nil {
		return State{}, nil, fmt.Errorf("open canonical state: %w", err)
	}
	file := os.NewFile(uintptr(fd), stateFileName)
	if file == nil {
		_ = syscall.Close(fd)
		return State{}, nil, errors.New("retain canonical state descriptor")
	}
	defer func() { _ = file.Close() }()
	if err := authenticateStateFile(fd, 0o600); err != nil {
		return State{}, nil, fmt.Errorf("%w: %v", ErrStateStoreCorrupt, err)
	}
	payload, err := io.ReadAll(io.LimitReader(file, MaxStateBytes+1))
	if err != nil {
		return State{}, nil, fmt.Errorf("read canonical state: %w", err)
	}
	if len(payload) > MaxStateBytes {
		return State{}, nil, fmt.Errorf("%w: canonical state exceeds limit", ErrStateStoreCorrupt)
	}
	state, err := UnmarshalState(payload)
	if err != nil {
		return State{}, nil, fmt.Errorf("%w: %v", ErrStateStoreCorrupt, err)
	}
	return state, payload, nil
}

func authenticateStateFile(fd int, mode os.FileMode) error {
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil {
		return err
	}
	if stat.Mode&syscall.S_IFMT != syscall.S_IFREG || os.FileMode(stat.Mode&0o777).Perm() != mode.Perm() || stat.Uid != uint32(os.Geteuid()) {
		return ErrStateStoreAuthentication
	}
	return nil
}

func (s *StateStore) replaceCanonicalObserved(payload []byte, install *canonicalInstall) error {
	name, err := randomStateTemporaryName()
	if err != nil {
		return err
	}
	rootFD := int(s.root.Fd())
	fd, err := stateOpenat(rootFD, name, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("create state temporary: %w", err)
	}
	temporaryExists := true
	defer func() {
		if fd >= 0 {
			_ = syscall.Close(fd)
		}
		if temporaryExists {
			_ = stateUnlinkat(rootFD, name, 0)
		}
	}()
	if err := syscall.Fchmod(fd, 0o600); err != nil {
		return fmt.Errorf("chmod state temporary: %w", err)
	}
	if err := authenticateStateFile(fd, 0o600); err != nil {
		return fmt.Errorf("authenticate state temporary: %w", err)
	}
	if err := s.writeAll(fd, payload); err != nil {
		return fmt.Errorf("write state temporary: %w", err)
	}
	if err := s.syncFile(fd); err != nil {
		return fmt.Errorf("sync state temporary: %w", err)
	}
	if err := syscall.Close(fd); err != nil {
		fd = -1
		return fmt.Errorf("close state temporary: %w", err)
	}
	fd = -1
	if s.faults.beforeRename != nil {
		if err := s.faults.beforeRename(); err != nil {
			return err
		}
	}
	if err := s.rename(rootFD, name, rootFD, stateFileName); err != nil {
		if install != nil {
			_, current, readErr := s.readCanonical()
			install.renamed = readErr == nil && bytes.Equal(current, payload)
		}
		return fmt.Errorf("replace canonical state: %w", err)
	}
	temporaryExists = false
	if install != nil {
		install.renamed = true
	}
	if s.faults.afterRename != nil {
		if err := s.faults.afterRename(); err != nil {
			return err
		}
	}
	if err := s.syncDirectory(rootFD); err != nil {
		return fmt.Errorf("sync state directory: %w", err)
	}
	if install != nil {
		install.directorySynced = true
	}
	if s.faults.afterDirSync != nil {
		if err := s.faults.afterDirSync(); err != nil {
			return err
		}
	}
	return nil
}

// MutationJournal contains only authority, request and generation evidence.
type MutationJournal struct {
	Version        int                  `json:"version"`
	Authority      string               `json:"authority"`
	ShellID        string               `json:"shell_id,omitempty"`
	OperationID    string               `json:"operation_id"`
	Kind           WorkflowMutationKind `json:"kind"`
	Request        string               `json:"request_fingerprint"`
	Start          string               `json:"starting_fingerprint"`
	Revision       uint64               `json:"starting_revision"`
	BaseOID        string               `json:"base_oid"`
	TargetOID      string               `json:"target_oid"`
	Create         bool                 `json:"create"`
	Authentication string               `json:"authentication"`
}

func (j MutationJournal) valid() bool {
	return j.Version == 1 && validStateToken(j.OperationID) &&
		((j.Authority == "shell" && validStateToken(j.ShellID)) || (j.Authority == "command" && j.ShellID == "")) &&
		(j.Kind == MutationCheckout || (j.Kind == MutationResetHard && !j.Create && j.BaseOID == j.TargetOID)) &&
		validJournalFingerprint(j.Request) && validJournalFingerprint(j.Start) && validJournalFingerprint(j.Authentication) &&
		j.Revision != 0 && j.Revision != ^uint64(0) && stateOIDRE.MatchString(j.BaseOID) && stateOIDRE.MatchString(j.TargetOID)
}

func validJournalFingerprint(encoded string) bool {
	_, err := decodeFingerprint(encoded, false)
	return err == nil
}

func (s *StateStore) openMutationJournal() (*os.File, error) {
	fd, err := stateOpenat(int(s.root.Fd()), mutationJournalName,
		syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, ErrStateStoreAuthentication
	}
	file := os.NewFile(uintptr(fd), mutationJournalName)
	if err := authenticateStateFile(fd, 0o600); err != nil {
		_ = file.Close()
		return nil, ErrStateStoreAuthentication
	}
	return file, nil
}

func (s *StateStore) authenticateMutationBinding(lock, file *os.File) error {
	if err := s.authenticateWriteAuthority(lock); err != nil {
		return err
	}
	current, err := s.openMutationJournal()
	if err != nil || current == nil {
		return ErrStateStoreAuthentication
	}
	defer func() { _ = current.Close() }()
	old, err := file.Stat()
	if err != nil {
		return ErrStateStoreAuthentication
	}
	now, err := current.Stat()
	if err != nil || !os.SameFile(old, now) {
		return ErrStateStoreAuthentication
	}
	return nil
}

func (s *StateStore) mutationAuthentication(lock, file *os.File, j MutationJournal, key []byte) (string, error) {
	var stat, lockStat syscall.Stat_t
	if err := syscall.Fstat(int(file.Fd()), &stat); err != nil || stat.Nlink != 1 {
		return "", ErrStateStoreAuthentication
	}
	if err := syscall.Fstat(int(lock.Fd()), &lockStat); err != nil {
		return "", ErrStateStoreAuthentication
	}
	j.Authentication = ""
	wire, err := json.Marshal(j)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "zsh-pro/worktree-operation/v1:%d:%d:%d:%d:%d:%d:",
		s.identity.dev, s.identity.ino, lockStat.Dev, lockStat.Ino, stat.Dev, stat.Ino)
	_, _ = mac.Write(wire)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

func (s *StateStore) readMutationJournal(lock, file *os.File, key []byte) (MutationJournal, error) {
	if err := s.authenticateMutationBinding(lock, file); err != nil {
		return MutationJournal{}, err
	}
	var j MutationJournal
	payload, err := io.ReadAll(io.NewSectionReader(file, 0, maxMutationJournalBytes+1))
	if err != nil || len(payload) > maxMutationJournalBytes || json.Unmarshal(payload, &j) != nil || !j.valid() {
		return MutationJournal{}, ErrStateStoreCorrupt
	}
	canonical, err := json.Marshal(j)
	if err != nil || !bytes.Equal(canonical, payload) {
		return MutationJournal{}, ErrStateStoreCorrupt
	}
	want, err := s.mutationAuthentication(lock, file, j, key)
	if err != nil || !hmac.Equal([]byte(want), []byte(j.Authentication)) {
		return MutationJournal{}, ErrStateStoreAuthentication
	}
	return j, s.authenticateMutationBinding(lock, file)
}

func (s *StateStore) createMutationJournal(ctx context.Context, lock *os.File, j *MutationJournal, key []byte) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.faults.beforeJournal != nil {
		if err := s.faults.beforeJournal(); err != nil {
			return nil, err
		}
	}
	name, err := randomStateTemporaryName()
	if err != nil {
		return nil, err
	}
	rootFD := int(s.root.Fd())
	fd, err := stateOpenat(rootFD, name, syscall.O_RDWR|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	installed := false
	defer func() {
		if !installed {
			_ = file.Close()
			_ = stateUnlinkat(rootFD, name, 0)
		}
	}()
	if err := syscall.Fchmod(fd, 0o600); err != nil {
		return nil, err
	}
	j.Authentication, err = s.mutationAuthentication(lock, file, *j, key)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(j)
	if err != nil || !j.valid() || len(payload) > maxMutationJournalBytes {
		return nil, ErrStateStoreCorrupt
	}
	if err := s.writeAll(fd, payload); err != nil {
		return nil, err
	}
	if err := s.syncFile(fd); err != nil {
		return nil, err
	}
	if err := s.authenticateWriteAuthority(lock); err != nil {
		return nil, err
	}
	current, err := s.openMutationJournal()
	if current != nil {
		_ = current.Close()
	}
	if err != nil || current != nil {
		return nil, ErrStateStoreAuthentication
	}
	if err := stateInstallExclusive(rootFD, name, mutationJournalName); err != nil {
		return nil, err
	}
	installed = true
	if err := s.authenticateMutationBinding(lock, file); err != nil {
		return file, err
	}
	return file, s.syncDirectory(rootFD)
}

func (s *StateStore) clearMutationJournal(lock, file *os.File, j MutationJournal, key []byte) error {
	if s.faults.beforeJournalClear != nil {
		if err := s.faults.beforeJournalClear(); err != nil {
			return err
		}
	}
	current, err := s.readMutationJournal(lock, file, key)
	if err != nil || current != j {
		return ErrStateStoreAuthentication
	}
	rootFD := int(s.root.Fd())
	if err := stateUnlinkat(rootFD, mutationJournalName, 0); err != nil {
		return err
	}
	if s.faults.afterJournalUnlink != nil {
		if err := s.faults.afterJournalUnlink(); err != nil {
			return err
		}
	}
	return s.syncDirectory(rootFD)
}

func randomStateTemporaryName() (string, error) {
	var nonce [16]byte
	if _, err := io.ReadFull(rand.Reader, nonce[:]); err != nil {
		return "", fmt.Errorf("generate state temporary name: %w", err)
	}
	return stateTemporaryPrefix + hex.EncodeToString(nonce[:]), nil
}

func (s *StateStore) writeAll(fd int, payload []byte) error {
	write := syscall.Write
	if s.faults.write != nil {
		write = s.faults.write
	}
	for len(payload) != 0 {
		written, err := write(fd, payload)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if written <= 0 || written > len(payload) {
			return io.ErrShortWrite
		}
		payload = payload[written:]
	}
	return nil
}

func (s *StateStore) syncFile(fd int) error {
	if s.faults.fileSync != nil {
		return s.faults.fileSync(fd)
	}
	return syscall.Fsync(fd)
}

func (s *StateStore) rename(oldRoot int, oldName string, newRoot int, newName string) error {
	if s.faults.rename != nil {
		return s.faults.rename(oldRoot, oldName, newRoot, newName)
	}
	return stateRenameat(oldRoot, oldName, newRoot, newName)
}

func (s *StateStore) syncDirectory(fd int) error {
	if s.faults.dirSync != nil {
		return s.faults.dirSync(fd)
	}
	return syscall.Fsync(fd)
}

// appendForensic emits only causal counts. It is deliberately not required to
// reconstruct state and never includes captured values, conflicts, or errors.
func (s *StateStore) appendForensic(state State) error {
	payload := []byte(fmt.Sprintf("revision=%d events=%d shells=%d receipts=%d\n", state.HeadRevision, len(state.Events), len(state.Shells), len(state.OperationReceipts)))
	rootFD := int(s.root.Fd())
	fd, err := stateOpenat(rootFD, stateForensicFileName, syscall.O_WRONLY|syscall.O_APPEND|syscall.O_CREAT|syscall.O_EXCL|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600)
	created := err == nil
	if errors.Is(err, syscall.EEXIST) {
		fd, err = stateOpenat(rootFD, stateForensicFileName, syscall.O_WRONLY|syscall.O_APPEND|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	}
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }()
	if created {
		if err := syscall.Fchmod(fd, 0o600); err != nil {
			return err
		}
	}
	if err := authenticateStateFile(fd, 0o600); err != nil {
		return err
	}
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil {
		return err
	}
	if stat.Size+int64(len(payload)) > maxStateForensicFileBytes {
		if err := syscall.Ftruncate(fd, 0); err != nil {
			return err
		}
		if _, err := syscall.Seek(fd, 0, io.SeekStart); err != nil {
			return err
		}
	}
	write := syscall.Write
	if s.faults.forensicAppend != nil {
		write = s.faults.forensicAppend
	}
	for len(payload) != 0 {
		written, err := write(fd, payload)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if written <= 0 || written > len(payload) {
			return io.ErrShortWrite
		}
		payload = payload[written:]
	}
	return syscall.Fsync(fd)
}

// The standard syscall package exposes these descriptor-relative operations
// unevenly across Linux and Darwin. Keep the wrappers here so neither target
// falls back to reopening an authenticated path.
func stateOpenat(fd int, path string, flags int, perm uint32) (int, error) {
	pointer, err := syscall.BytePtrFromString(path)
	if err != nil {
		return -1, err
	}
	number, _, _, supported := stateAtSyscallNumbers()
	if !supported {
		return -1, syscall.ENOSYS
	}
	opened, _, callErr := syscall.Syscall6(number, uintptr(fd), uintptr(unsafe.Pointer(pointer)), uintptr(flags), uintptr(perm), 0, 0)
	if callErr != 0 {
		return -1, callErr
	}
	return int(opened), nil
}

func stateUnlinkat(fd int, path string, flags int) error {
	pointer, err := syscall.BytePtrFromString(path)
	if err != nil {
		return err
	}
	_, number, _, supported := stateAtSyscallNumbers()
	if !supported {
		return syscall.ENOSYS
	}
	_, _, callErr := syscall.Syscall6(number, uintptr(fd), uintptr(unsafe.Pointer(pointer)), uintptr(flags), 0, 0, 0)
	if callErr != 0 {
		return callErr
	}
	return nil
}

func stateInstallExclusive(root int, temporary, fixed string) error {
	// Linux renameat2 RENAME_NOREPLACE and Darwin renameatx_np
	// RENAME_EXCL differ in syscall number and flag value.
	if runtime.GOOS == "darwin" {
		return stateRename(root, temporary, root, fixed, 488, 4)
	}
	switch runtime.GOARCH {
	case "amd64":
		return stateRename(root, temporary, root, fixed, 316, 1)
	case "arm64", "riscv64", "loong64":
		return stateRename(root, temporary, root, fixed, 276, 1)
	case "386":
		return stateRename(root, temporary, root, fixed, 353, 1)
	case "arm":
		return stateRename(root, temporary, root, fixed, 382, 1)
	case "ppc64", "ppc64le":
		return stateRename(root, temporary, root, fixed, 357, 1)
	case "s390x":
		return stateRename(root, temporary, root, fixed, 347, 1)
	case "mips", "mipsle":
		return stateRename(root, temporary, root, fixed, 4351, 1)
	case "mips64", "mips64le":
		return stateRename(root, temporary, root, fixed, 5311, 1)
	default:
		return syscall.ENOSYS
	}
}

func stateRenameat(oldFD int, oldPath string, newFD int, newPath string) error {
	_, _, number, supported := stateAtSyscallNumbers()
	if !supported {
		return syscall.ENOSYS
	}
	return stateRename(oldFD, oldPath, newFD, newPath, number, 0)
}

func stateRename(oldFD int, oldPath string, newFD int, newPath string, number, flags uintptr) error {
	oldPointer, err := syscall.BytePtrFromString(oldPath)
	if err != nil {
		return err
	}
	newPointer, err := syscall.BytePtrFromString(newPath)
	if err != nil {
		return err
	}
	_, _, callErr := syscall.Syscall6(number, uintptr(oldFD), uintptr(unsafe.Pointer(oldPointer)), uintptr(newFD), uintptr(unsafe.Pointer(newPointer)), flags, 0)
	if callErr != 0 {
		return callErr
	}
	return nil
}

func stateAtSyscallNumbers() (openat, unlinkat, renameat uintptr, supported bool) {
	if runtime.GOOS == "darwin" {
		return 463, 472, 465, true
	}
	switch runtime.GOARCH {
	case "amd64":
		return 257, 263, 264, true
	case "arm64":
		return 56, 35, 38, true
	case "386":
		return 295, 301, 302, true
	case "arm":
		return 322, 328, 329, true
	case "ppc64", "ppc64le":
		return 286, 292, 293, true
	case "s390x":
		return 288, 294, 295, true
	case "mips", "mipsle":
		return 4288, 4294, 4295, true
	case "mips64", "mips64le":
		return 5247, 5253, 5254, true
	case "riscv64", "loong64":
		// These architectures expose renameat2; the fifth argument is the
		// zero flags value already supplied by stateRenameat.
		return 56, 35, 276, true
	default:
		return 0, 0, 0, false
	}
}
