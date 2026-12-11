package store

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"zsh-pro/core/model"
)

// emptyTreeSHA is git's well-known empty-tree object id (`git hash-object -t tree
// /dev/null`). It seeds a root commit for a brand-new baseline branch without
// staging any blob — used by Plan 02's Init.
const emptyTreeSHA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// gitTimeout is the per-call subprocess timeout, mirroring the 5s zsh -f timeout
// in the zsh provider's introspect.go.
const gitTimeout = 5 * time.Second

// gitRunner drives the git binary as a subprocess against a single repo directory.
// It mirrors the introspect.go shape verbatim: context.WithTimeout + defer cancel
// + exec.CommandContext, separate stdout/stderr buffers, and a mapped (never raw)
// error on failure (D-11). The store never imports a git library (go-git rejected).
type gitRunner struct {
	repoDir string // path to the bare git repo ($ZSHPRO_HOME)

	beforeStart func([]string)
	// gitVersionOutput is a test seam for the fail-closed transaction-verb
	// compatibility check. Production runners always execute `git version`.
	gitVersionOutput func(context.Context) ([]byte, error)

	// runtimeRoot is non-nil only for a sourced-loader capture. Every git
	// subprocess starts from this descriptor's /dev/fd spelling before exec and
	// inherits it as fd 3 with a relative GIT_DIR. The resulting working
	// directory preserves the authenticated object even if its old pathname is
	// replaced meanwhile.
	runtimeRoot       *os.File
	runtimeExecutable func(context.Context) string

	// Candidate runners use a transaction-private index and object directory.
	// The alternate object directory is always the authenticated bare store's
	// object database, never an inherited GIT_* setting.
	privateIndexFile       string
	privateObjectDirectory string
	privateAlternateObject string

	// refEvent is a per-runner test seam for the staged update-ref protocol. It
	// never receives object IDs, refs, backend keys, or other caller data.
	refEvent func(string)
}

type worktreeBlobOIDs struct {
	profileJSON string
	profileZSH  string
}

func parseWorktreeTreeEntries(tree []byte, objectIDLength int) (worktreeBlobOIDs, error) {
	if (objectIDLength != 40 && objectIDLength != 64) || len(tree) == 0 || tree[len(tree)-1] != 0 {
		return worktreeBlobOIDs{}, ErrGitCommand
	}
	records := bytes.Split(tree[:len(tree)-1], []byte{0})
	if len(records) != 2 {
		return worktreeBlobOIDs{}, ErrGitCommand
	}
	var result worktreeBlobOIDs
	seen := make(map[string]bool, 2)
	for _, record := range records {
		header, pathBytes, ok := bytes.Cut(record, []byte{'\t'})
		if !ok || bytes.Contains(pathBytes, []byte{'\t'}) {
			return worktreeBlobOIDs{}, ErrGitCommand
		}
		fields := bytes.Split(header, []byte{' '})
		if len(fields) != 3 || string(fields[0]) != "100644" || string(fields[1]) != "blob" {
			return worktreeBlobOIDs{}, ErrGitCommand
		}
		objectID := string(fields[2])
		path := string(pathBytes)
		if len(objectID) != objectIDLength || !validGitObjectID(objectID) || seen[path] {
			return worktreeBlobOIDs{}, ErrGitCommand
		}
		seen[path] = true
		switch path {
		case "profile.json":
			result.profileJSON = objectID
		case "profile.zsh":
			result.profileZSH = objectID
		default:
			return worktreeBlobOIDs{}, ErrGitCommand
		}
	}
	if result.profileJSON == "" || result.profileZSH == "" {
		return worktreeBlobOIDs{}, ErrGitCommand
	}
	return result, nil
}

// validatedHeadRef is the only value accepted by direct-ref reads and staged
// mutations. Its field is intentionally private: public ingest can obtain only
// mainHeadRef, while the legacy adapter must validate a branch before calling
// validatedHeadRefForBranch.
type validatedHeadRef struct {
	name string
}

func mainHeadRef() validatedHeadRef {
	return validatedHeadRef{name: "refs/heads/main"}
}

func validatedHeadRefForBranch(branch string) (validatedHeadRef, error) {
	if err := validBranchName(branch); err != nil {
		return validatedHeadRef{}, err
	}
	return validatedHeadRef{name: "refs/heads/" + branch}, nil
}

func (ref validatedHeadRef) valid() bool {
	if !strings.HasPrefix(ref.name, "refs/heads/") {
		return false
	}
	return validBranchName(strings.TrimPrefix(ref.name, "refs/heads/")) == nil
}

func (g gitRunner) emitRefEvent(event string) {
	if g.refEvent != nil {
		g.refEvent(event)
	}
}

// ownedEnvironment is the complete Git environment owned by zsh-pro. It starts
// from the process environment only after removing every GIT_* variable: Git
// treats several of those variables as higher precedence than command-line
// repository selection, so carrying one through could redirect a supposedly
// bare-store operation into a caller-controlled worktree or object database.
func (g gitRunner) ownedEnvironment() []string {
	environment := make([]string, 0, len(os.Environ())+6)
	for _, entry := range os.Environ() {
		name, _, ok := strings.Cut(entry, "=")
		if ok && (strings.HasPrefix(name, "GIT_") || name == "LC_ALL") {
			continue
		}
		environment = append(environment, entry)
	}
	gitDir := g.repoDir
	if g.runtimeRoot != nil {
		// command anchors the child in its authenticated descriptor and GIT_DIR
		// stays relative to that descriptor. No source path is re-opened.
		gitDir = "."
	}
	environment = append(environment,
		"GIT_DIR="+gitDir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"LC_ALL=C",
	)
	if g.privateIndexFile != "" {
		environment = append(environment, "GIT_INDEX_FILE="+g.privateIndexFile)
	}
	if g.privateObjectDirectory != "" {
		environment = append(environment, "GIT_OBJECT_DIRECTORY="+g.privateObjectDirectory)
	}
	if g.privateAlternateObject != "" {
		environment = append(environment, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+g.privateAlternateObject)
	}
	return environment
}

// withPrivateQuarantine returns a copy of g whose writes are isolated to a
// transaction-owned index and object directory. The source object directory is
// available read-only to Git through a controlled alternate, so candidates can
// read their baseline without mutating the real bare store.
func (g gitRunner) candidate(indexFile, objectDirectory string) gitRunner {
	candidate := g
	candidate.privateIndexFile = indexFile
	candidate.privateObjectDirectory = objectDirectory
	if g.runtimeRoot == nil {
		candidate.privateAlternateObject = quoteGitPath(filepath.Join(g.repoDir, "objects"))
	} else {
		candidate.privateAlternateObject = quoteGitPath("objects")
	}
	return candidate
}

// quoteGitPath emits the C-style quoting Git requires for one alternate object
// directory entry. In particular, a colon remains data inside the quotes rather
// than becoming the Unix alternate-path separator.
func quoteGitPath(path string) string {
	var quoted strings.Builder
	quoted.Grow(len(path) + 2)
	quoted.WriteByte('"')
	for _, value := range []byte(path) {
		switch value {
		case '\\', '"':
			quoted.WriteByte('\\')
			quoted.WriteByte(value)
		default:
			if value < 0x20 || value == 0x7f {
				quoted.WriteByte('\\')
				quoted.WriteByte('0' + (value >> 6))
				quoted.WriteByte('0' + ((value >> 3) & 0x7))
				quoted.WriteByte('0' + (value & 0x7))
				continue
			}
			quoted.WriteByte(value)
		}
	}
	quoted.WriteByte('"')
	return quoted.String()
}

func validateGitArgv(args []string) error {
	if len(args) == 0 {
		return ErrGitCommand
	}

	validAtom := func(value string) bool {
		return value != "" && !strings.HasPrefix(value, "-") && !strings.ContainsRune(value, '\x00')
	}
	allAtoms := func(values []string) bool {
		for _, value := range values {
			if !validAtom(value) {
				return false
			}
		}
		return true
	}

	switch args[0] {
	case "-c":
		return validateWorkflowRefUpdate(args)
	case "reflog":
		if len(args) == 5 && args[1] == "show" && args[2] == "-1" &&
			args[3] == "--format=%H%n%gs" && (validatedHeadRef{name: args[4]}).valid() {
			return nil
		}
	case "version":
		if len(args) == 1 {
			return nil
		}
	case "init":
		return validInitArgv(args)
	case "rev-parse":
		if len(args) == 2 && (args[1] == "--is-bare-repository" || validAtom(args[1])) {
			return nil
		}
	case "cat-file":
		if len(args) == 3 && args[1] == "-e" && validAtom(args[2]) {
			return nil
		}
		if len(args) == 3 && (args[1] == "-t" || args[1] == "blob") && validGitObjectID(args[2]) {
			return nil
		}
	case "show":
		if len(args) == 2 && validAtom(args[1]) {
			return nil
		}
	case "for-each-ref":
		if len(args) == 3 && strings.HasPrefix(args[1], "--format=") && validAtom(args[2]) {
			return nil
		}
	case "hash-object":
		if len(args) == 3 && args[1] == "-w" && args[2] == "--stdin" {
			return nil
		}
	case "update-ref":
		if len(args) == 3 && args[1] == "--no-deref" && args[2] == "--stdin" {
			return nil
		}
		if len(args) == 4 && args[1] == "-d" && allAtoms(args[2:]) {
			return nil
		}
		if (len(args) == 3 || len(args) == 4) && allAtoms(args[1:]) {
			return nil
		}
	case "read-tree":
		if len(args) == 2 && (args[1] == "--empty" || validAtom(args[1])) {
			return nil
		}
	case "update-index":
		if len(args) == 4 && args[1] == "--add" && args[2] == "--cacheinfo" &&
			strings.HasPrefix(args[3], "100644,") && !strings.ContainsRune(args[3], '\x00') {
			return nil
		}
	case "write-tree":
		if len(args) == 1 {
			return nil
		}
	case "commit-tree":
		if len(args) >= 4 && validAtom(args[1]) {
			for index := 2; index < len(args); {
				switch args[index] {
				case "-m":
					if index+1 >= len(args) || args[index+1] == "" || strings.ContainsRune(args[index+1], '\x00') {
						return ErrGitCommand
					}
					index += 2
				case "-p":
					if index+1 >= len(args) || !validAtom(args[index+1]) {
						return ErrGitCommand
					}
					index += 2
				default:
					return ErrGitCommand
				}
			}
			return nil
		}
	case "ls-tree":
		if len(args) == 3 && args[1] == "-z" && validGitObjectID(args[2]) {
			return nil
		}
		if len(args) == 5 && args[1] == "-z" && validAtom(args[2]) && args[3] == "--" && args[4] == "profile.json" {
			return nil
		}
	case "show-ref":
		if len(args) == 4 && args[1] == "--verify" && args[2] == "--hash" && validAtom(args[3]) {
			return nil
		}
	}
	return ErrGitCommand
}

func validateWorkflowRefUpdate(args []string) error {
	prefix := []string{"-c", "core.fsync=reference", "-c", "user.name=zsh-pro", "-c", "user.email=zsh-pro@local",
		"update-ref", "--no-deref"}
	if len(args) < len(prefix) || !slices.Equal(args[:len(prefix)], prefix) {
		return ErrGitCommand
	}
	args = args[len(prefix):]
	if len(args) == 6 {
		if args[0] != "--create-reflog" || args[1] != "-m" {
			return ErrGitCommand
		}
		hash, ok := strings.CutPrefix(args[2], "zsh-pro worktree ")
		if !ok {
			return ErrGitCommand
		}
		if _, err := mutationRefProof([]string{hash}); err != nil {
			return err
		}
		args = args[3:]
	}
	if len(args) != 3 || !(validatedHeadRef{name: args[0]}).valid() ||
		!validGitObjectID(args[1]) || args[2] != strings.Repeat("0", len(args[1])) {
		return ErrGitCommand
	}
	return nil
}

func validInitArgv(args []string) error {
	if len(args) != 4 || args[1] != "--bare" || args[2] != "-b" || args[3] != "main" {
		return ErrGitCommand
	}
	return nil
}

// newGitRunner constructs a gitRunner after a one-time exec.LookPath("git") guard,
// mirroring the introspect.go absence check. An absent git binary degrades to
// ErrGitAbsent — never a crash (D-06).
func newGitRunner(dir string) (gitRunner, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return gitRunner{}, ErrGitAbsent
	}
	canonical, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return gitRunner{}, ErrGitCommand
	}
	return gitRunner{repoDir: canonical}, nil
}

// newRuntimeGitRunner anchors all git operations to root rather than a caller
// pathname. Platform code resolves the retained descriptor immediately before
// process start, and the same directory remains open as child fd 3.
func newRuntimeGitRunner(root *os.File) (gitRunner, error) {
	if root == nil {
		return gitRunner{}, ErrGitCommand
	}
	path, err := exec.LookPath("git")
	if err != nil {
		return gitRunner{}, ErrGitAbsent
	}
	runner := gitRunner{repoDir: ".", runtimeRoot: root}
	if runtime.GOOS == "darwin" && path == "/usr/bin/git" {
		// Apple's launcher resolves the active developer tools on each exec.
		// Resolve it once when this operation first needs Git. Ordinary shell
		// hooks never need to start either xcrun or Git.
		var once sync.Once
		runner.runtimeExecutable = func(ctx context.Context) string {
			once.Do(func() {
				out, err := exec.CommandContext(ctx, "/usr/bin/xcrun", "--find", "git").Output()
				resolved := strings.TrimSpace(string(out))
				if err == nil && filepath.IsAbs(resolved) && filepath.Base(resolved) == "git" {
					path = resolved
				}
			})
			return path
		}
	}
	return runner, nil
}

func (g gitRunner) command(ctx context.Context, args ...string) (*exec.Cmd, error) {
	if err := validateGitArgv(args); err != nil {
		return nil, err
	}
	if g.runtimeRoot == nil {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = g.ownedEnvironment()
		return cmd, nil
	}
	binary := "git"
	if g.runtimeExecutable != nil {
		binary = g.runtimeExecutable(ctx)
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.ExtraFiles = []*os.File{g.runtimeRoot}
	cmd.Env = g.ownedEnvironment()
	if err := g.refreshRuntimeCommand(cmd); err != nil {
		return nil, err
	}
	return cmd, nil
}

func (g gitRunner) refreshRuntimeCommand(cmd *exec.Cmd) error {
	if g.runtimeRoot == nil {
		return nil
	}
	if cmd == nil {
		return ErrGitCommand
	}
	directory, err := runtimeGitWorkingDirectory(g.runtimeRoot)
	if err != nil {
		return ErrGitCommand
	}
	cmd.Dir = directory
	return nil
}

func (g gitRunner) runRaw(ctx context.Context, stdin []byte, args ...string) ([]byte, string, error) {
	cmd, err := g.command(ctx, args...)
	if err != nil {
		return nil, "", err
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if g.beforeStart != nil {
		g.beforeStart(args)
	}
	if err := g.refreshRuntimeCommand(cmd); err != nil {
		return nil, "", err
	}
	if err := cmd.Run(); err != nil {
		return nil, errb.String(), err
	}
	return out.Bytes(), errb.String(), nil
}

// run executes `git -C <repoDir> <args...>` with a timeout, returning stdout on
// success and a zsh-pro-phrased mapped error on failure (raw stderr is never
// surfaced — D-11, Pitfall 4). This is the canonical shape lifted from the zsh
// provider's introspect.go subprocess runner.
func (g gitRunner) run(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()

	out, errb, err := g.runRaw(ctx, nil, args...)
	if err != nil {
		return nil, mapGitError(err, errb)
	}
	return out, nil
}

// runStdin is run with content piped to git's stdin (needed for
// `hash-object -w --stdin`, which writes a blob from stdin content).
func (g gitRunner) runStdin(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()

	out, errb, err := g.runRaw(ctx, stdin, args...)
	if err != nil {
		return nil, mapGitError(err, errb)
	}
	return out, nil
}

// runCommit runs git with a deterministic commit environment so commit SHAs are
// byte-stable across runs (Pitfall 2): it pins GIT_DIR, an isolated temp
// GIT_INDEX_FILE (outside any working tree), and fixed author/committer
// name/email/date. ts is the commit timestamp (e.g. "0 +0000" or RFC2822). It is
// used by Plan 02's Commit for the temp-index write-tree -> commit-tree path.
func (g gitRunner) runCommit(ctx context.Context, tmpIndex, ts string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()

	cmd, err := g.command(ctx, args...)
	if err != nil {
		return nil, mapGitError(err, "")
	}
	cmd.Env = replaceGitEnvironment(cmd.Env,
		"GIT_INDEX_FILE="+tmpIndex,
		"GIT_AUTHOR_NAME=zsh-pro",
		"GIT_AUTHOR_EMAIL=zsh-pro@local",
		"GIT_AUTHOR_DATE="+ts,
		"GIT_COMMITTER_NAME=zsh-pro",
		"GIT_COMMITTER_EMAIL=zsh-pro@local",
		"GIT_COMMITTER_DATE="+ts,
	)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if g.beforeStart != nil {
		g.beforeStart(args)
	}
	if err := g.refreshRuntimeCommand(cmd); err != nil {
		return nil, mapGitError(err, "")
	}
	if err := cmd.Run(); err != nil {
		return nil, mapGitError(err, errb.String())
	}
	return out.Bytes(), nil
}

// replaceGitEnvironment replaces owned GIT values rather than appending a
// duplicate assignment. exec accepts duplicates but their resolution varies by
// consumer, which would undermine the transaction-private index guarantee.
func replaceGitEnvironment(environment []string, replacements ...string) []string {
	result := make([]string, 0, len(environment)+len(replacements))
	for _, entry := range environment {
		name, _, ok := strings.Cut(entry, "=")
		if !ok {
			result = append(result, entry)
			continue
		}
		replaced := false
		for _, replacement := range replacements {
			replacementName, _, _ := strings.Cut(replacement, "=")
			if name == replacementName {
				replaced = true
				break
			}
		}
		if !replaced {
			result = append(result, entry)
		}
	}
	return append(result, replacements...)
}

// mapGitError translates a git subprocess failure into a zsh-pro-phrased typed
// error. It MUST NOT embed the raw stderr (D-11; T-03-01): the user never sees
// `fatal: ...`. The stderr argument is accepted for symmetry / future
// fine-grained mapping but is deliberately not interpolated into the message.
func mapGitError(err error, stderr string) error {
	_ = err    // exit state could refine the mapping later; never surfaced raw
	_ = stderr // raw git stderr is intentionally discarded (D-11)
	return ErrGitCommand
}

// --- Plumbing primitives (thin argv wrappers Plan 02 composes) -----------------
// None of these implement Init/Read/Commit orchestration (that is Plan 02); each
// is just the right git plumbing verb behind the timeout+degrade subprocess shape.

// hashObject writes content to the object DB as a blob and returns its 40-char SHA
// (`git hash-object -w --stdin`). Content flows via stdin, never argv or disk.
func (g gitRunner) hashObject(ctx context.Context, content []byte) (string, error) {
	out, err := g.runStdin(ctx, content, "hash-object", "-w", "--stdin")
	if err != nil {
		return "", err
	}
	return string(bytes.TrimSpace(out)), nil
}

// catFileExists reports whether ref resolves to an existing object
// (`git cat-file -e <ref>`: exit 0 => true). A clean existence probe with no raw
// error surfaced.
func (g gitRunner) catFileExists(ctx context.Context, ref string) bool {
	_, err := g.run(ctx, "cat-file", "-e", ref)
	return err == nil
}

// show returns the bytes of ref from the object DB (`git show <ref>`), e.g.
// `<branch>:profile.json`. Used for reads — never a working-tree checkout (D-12).
func (g gitRunner) show(ctx context.Context, ref string) ([]byte, error) {
	return g.run(ctx, "show", ref)
}

// objectType returns the direct type of one exact object ID. It never peels a
// tag or resolves a symbolic caller expression.
func (g gitRunner) objectType(ctx context.Context, objectID string) (string, error) {
	if !validGitObjectID(objectID) {
		return "", ErrGitCommand
	}
	out, err := g.run(ctx, "cat-file", "-t", objectID)
	if err != nil {
		return "", err
	}
	return string(bytes.TrimSpace(out)), nil
}

// readBlob reads one already-validated blob object without accepting a revision
// expression or path selector.
func (g gitRunner) readBlob(ctx context.Context, objectID string) ([]byte, error) {
	if !validGitObjectID(objectID) {
		return nil, ErrGitCommand
	}
	return g.run(ctx, "cat-file", "blob", objectID)
}

// worktreeBlobsAtRevision authenticates an exact commit and its complete root
// tree shape before any payload is decoded.
func (g gitRunner) worktreeBlobsAtRevision(ctx context.Context, revision string) (worktreeBlobOIDs, error) {
	if !validGitObjectID(revision) {
		return worktreeBlobOIDs{}, ErrGitCommand
	}
	typeName, err := g.objectType(ctx, revision)
	if err != nil || typeName != "commit" {
		return worktreeBlobOIDs{}, ErrGitCommand
	}
	tree, err := g.run(ctx, "ls-tree", "-z", revision)
	if err != nil {
		return worktreeBlobOIDs{}, err
	}
	return parseWorktreeTreeEntries(tree, len(revision))
}

// forEachRef lists refs matching pattern as short names, one per line
// (`git for-each-ref --format=%(refname:short) <pattern>`). Used to enumerate
// profile branches.
func (g gitRunner) forEachRef(ctx context.Context, pattern string) ([]byte, error) {
	return g.run(ctx, "for-each-ref", "--format=%(refname:short)", pattern)
}

// revParse resolves ref to its object SHA (`git rev-parse <ref>`).
func (g gitRunner) revParse(ctx context.Context, ref string) (string, error) {
	out, err := g.run(ctx, "rev-parse", ref)
	if err != nil {
		return "", err
	}
	return string(bytes.TrimSpace(out)), nil
}

// updateRef atomically moves ref to point at sha (`git update-ref <ref> <sha>`).
func (g gitRunner) updateRef(ctx context.Context, ref, sha string) error {
	_, err := g.run(ctx, "update-ref", ref, sha)
	return err
}

// updateRefCAS moves ref only if it still equals old. An all-zero old value
// asserts that the ref remains absent.
func (g gitRunner) updateRefCAS(ctx context.Context, ref, sha, old string) error {
	_, err := g.run(ctx, "update-ref", ref, sha, old)
	return err
}

// deleteRefCAS deletes ref only if it still equals old. It is used to compensate a
// ref update that may have succeeded even when the caller observed an error.
func (g gitRunner) deleteRefCAS(ctx context.Context, ref, old string) error {
	_, err := g.run(ctx, "update-ref", "-d", ref, old)
	return err
}

// isBareRepo reports whether repoDir is a bare git repository
// (`git rev-parse --is-bare-repository` => "true"). Used by Plan 02's idempotent
// Init to detect an already-initialized store.
func (g gitRunner) isBareRepo(ctx context.Context) bool {
	out, err := g.run(ctx, "rev-parse", "--is-bare-repository")
	if err != nil {
		return false
	}
	return string(bytes.TrimSpace(out)) == "true"
}

func validGitObjectID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, char := range value {
		switch {
		case char >= '0' && char <= '9':
		case char >= 'a' && char <= 'f':
		case char >= 'A' && char <= 'F':
		default:
			return false
		}
	}
	return true
}

// validateDirectRef rejects every loose-ref redirection before Git is allowed
// to inspect the ref backend. Missing loose components are safe: the ref may be
// absent or stored directly in packed-refs. Existing components are checked with
// Lstat, and an existing leaf is opened O_NOFOLLOW and required to contain one
// direct object ID rather than symbolic-ref metadata.
func (g gitRunner) validateDirectRef(ref validatedHeadRef) error {
	if !ref.valid() {
		return ErrGitCommand
	}
	root, err := g.openVerifiedRoot()
	if err != nil {
		return ErrGitCommand
	}
	defer func() { _ = root.Close() }()
	if err := validatePackedRefsEntry(root); err != nil {
		return err
	}

	parts := strings.Split(ref.name, "/")
	for index := range parts {
		relative := filepath.Join(parts[:index+1]...)
		info, statErr := root.Lstat(relative)
		if errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		if statErr != nil || info.Mode()&os.ModeSymlink != 0 {
			return ErrGitCommand
		}
		if index < len(parts)-1 {
			if !info.IsDir() {
				return ErrGitCommand
			}
			continue
		}
		if info.IsDir() {
			// A directory at the exact leaf means the requested ref is absent while
			// nested refs (for example main/topic) may exist. It is not a redirect.
			return nil
		}
		if !info.Mode().IsRegular() {
			return ErrGitCommand
		}
		file, openErr := root.OpenFile(relative, os.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
		if openErr != nil {
			return ErrGitCommand
		}
		opened, openedErr := file.Stat()
		contents, readErr := io.ReadAll(io.LimitReader(file, 256))
		closeErr := file.Close()
		if openedErr != nil || readErr != nil || closeErr != nil || !os.SameFile(info, opened) {
			return ErrGitCommand
		}
		value := strings.TrimSpace(string(contents))
		if strings.HasPrefix(value, "ref:") || !validGitObjectID(value) {
			return ErrGitCommand
		}
	}
	return nil
}

// openVerifiedRoot anchors direct filesystem operations to the same
// repository as the Git subprocess. Confirm the opened directory identity
// before using it, including on platforms where resolving a descriptor
// yields a pathname.
func (g gitRunner) openVerifiedRoot() (*os.Root, error) {
	directory := g.repoDir
	var expected os.FileInfo
	var err error
	if g.runtimeRoot != nil {
		expected, err = g.runtimeRoot.Stat()
		if err != nil || !expected.IsDir() {
			return nil, ErrGitCommand
		}
		directory, err = runtimeGitWorkingDirectory(g.runtimeRoot)
	} else {
		expected, err = os.Lstat(directory)
	}
	if err != nil || !expected.IsDir() || expected.Mode()&os.ModeSymlink != 0 {
		return nil, ErrGitCommand
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, ErrGitCommand
	}
	current, err := root.Stat(".")
	if err != nil || !os.SameFile(expected, current) {
		_ = root.Close()
		return nil, ErrGitCommand
	}
	return root, nil
}

func validatePackedRefsEntry(root *os.Root) error {
	info, err := root.Lstat("packed-refs")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return ErrGitCommand
	}
	file, err := root.OpenFile("packed-refs", os.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return ErrGitCommand
	}
	opened, statErr := file.Stat()
	closeErr := file.Close()
	if statErr != nil || closeErr != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return ErrGitCommand
	}
	return nil
}

func (g gitRunner) observeDirectRef(ctx context.Context, ref validatedHeadRef) (string, bool, error) {
	return g.readDirectRef(ctx, ref, false)
}

func (g gitRunner) readDirectRef(ctx context.Context, ref validatedHeadRef, requireCommit bool) (string, bool, error) {
	if err := g.validateDirectRef(ref); err != nil {
		return "", false, err
	}
	format := "--format=%(refname)%00%(objectname)"
	if requireCommit {
		format += "%00%(objecttype)"
	}
	out, err := g.run(ctx, "for-each-ref", format, ref.name)
	if err != nil {
		return "", false, err
	}
	for _, line := range bytes.Split(bytes.TrimSpace(out), []byte{'\n'}) {
		name, value, ok := bytes.Cut(line, []byte{0})
		if !ok || string(name) != ref.name {
			continue
		}
		if requireCommit {
			var kind []byte
			value, kind, ok = bytes.Cut(value, []byte{0})
			if !ok || string(kind) != "commit" {
				return "", false, ErrGitCommand
			}
		}
		objectID := string(bytes.TrimSpace(value))
		if !validGitObjectID(objectID) {
			return "", false, ErrGitCommand
		}
		return objectID, true, nil
	}
	return "", false, nil
}

// encodeRefMutation is the sole update-ref mutation encoder. It accepts only an
// opaque validated head ref and validated object IDs; callers cannot inject a
// verb, raw ref, newline, or additional transaction frame.
func encodeRefMutation(
	ref validatedHeadRef,
	candidate string,
	refPresent bool,
	expected *string,
) ([]byte, error) {
	if !ref.valid() || !validGitObjectID(candidate) || refPresent != (expected != nil) {
		return nil, ErrGitCommand
	}
	if expected == nil {
		return []byte("create " + ref.name + " " + candidate + "\n"), nil
	}
	if !validGitObjectID(*expected) {
		return nil, ErrGitCommand
	}
	return []byte("update " + ref.name + " " + candidate + " " + *expected + "\n"), nil
}

// encodeRefGuard prepares a no-change expected-ref mutation. Holding its
// prepared transaction is the only authority to compensate backend state after
// a lost commit response whose authoritative ref still equals expected.
func encodeRefGuard(ref validatedHeadRef, expected *string, objectIDLength int) ([]byte, error) {
	if !ref.valid() || (objectIDLength != 40 && objectIDLength != 64) {
		return nil, ErrGitCommand
	}
	old := strings.Repeat("0", objectIDLength)
	if expected != nil {
		if !validGitObjectID(*expected) || len(*expected) != objectIDLength {
			return nil, ErrGitCommand
		}
		old = *expected
	}
	return []byte("verify " + ref.name + " " + old + "\n"), nil
}

type updateRefSession struct {
	runner gitRunner
	cancel context.CancelFunc
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	writer *bufio.Writer
	reader *bufio.Reader
	stderr bytes.Buffer

	mu            sync.Mutex
	live          bool
	locked        bool
	waited        bool
	commitWritten bool
}

// gitSupportsUpdateRefTransactions recognizes versions that include the
// explicit start/prepare/commit/abort verbs. Git's 2.27 release notes document
// those verbs as new in that release, so malformed or older version output is
// rejected rather than risking an effectful fallback protocol.
func gitSupportsUpdateRefTransactions(output []byte) bool {
	fields := strings.Fields(string(output))
	if len(fields) < 3 || fields[0] != "git" || fields[1] != "version" {
		return false
	}
	components := strings.Split(fields[2], ".")
	if len(components) < 3 {
		return false
	}
	major, err := strconv.Atoi(components[0])
	if err != nil {
		return false
	}
	minor, err := strconv.Atoi(components[1])
	if err != nil || leadingDecimal(components[2]) == "" {
		return false
	}
	return major > 2 || (major == 2 && minor >= 27)
}

func leadingDecimal(value string) string {
	for index, char := range value {
		if char < '0' || char > '9' {
			return value[:index]
		}
	}
	return value
}

func (g gitRunner) supportsUpdateRefTransactions(ctx context.Context) bool {
	var (
		output []byte
		err    error
	)
	if g.gitVersionOutput != nil {
		output, err = g.gitVersionOutput(ctx)
	} else {
		output, err = g.run(ctx, "version")
	}
	return err == nil && gitSupportsUpdateRefTransactions(output)
}

func (g gitRunner) startUpdateRefSession(ctx context.Context) (*updateRefSession, error) {
	if !g.supportsUpdateRefTransactions(ctx) {
		return nil, ErrGitCommand
	}
	processContext, cancel := context.WithTimeout(ctx, gitTimeout)
	cmd, err := g.command(processContext, "update-ref", "--no-deref", "--stdin")
	if err != nil {
		cancel()
		return nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, ErrGitCommand
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cancel()
		return nil, ErrGitCommand
	}
	session := &updateRefSession{
		runner: g,
		cancel: cancel,
		cmd:    cmd,
		stdin:  stdin,
		writer: bufio.NewWriter(stdin),
		reader: bufio.NewReader(stdout),
	}
	cmd.Stderr = &session.stderr
	if g.beforeStart != nil {
		g.beforeStart([]string{"update-ref", "--no-deref", "--stdin"})
	}
	if err := g.refreshRuntimeCommand(cmd); err != nil {
		_ = stdin.Close()
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		cancel()
		return nil, ErrGitCommand
	}
	if err := session.writeFrame("start\n", "start-write"); err != nil {
		_ = session.finish()
		return nil, err
	}
	if err := session.readAcknowledgement("start"); err != nil {
		_ = session.finish()
		return nil, err
	}
	session.live = true
	g.emitRefEvent("start-ok-live-unlocked")
	return session, nil
}

func (session *updateRefSession) writeFrame(frame, event string) error {
	if _, err := session.writer.WriteString(frame); err != nil {
		return ErrGitCommand
	}
	if err := session.writer.Flush(); err != nil {
		return ErrGitCommand
	}
	session.runner.emitRefEvent(event)
	return nil
}

func (session *updateRefSession) readAcknowledgement(command string) error {
	line, err := session.reader.ReadString('\n')
	if err != nil || line != command+": ok\n" {
		return ErrGitCommand
	}
	return nil
}

func (session *updateRefSession) Prepare(mutation []byte) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	if !session.live || session.locked || len(mutation) == 0 || mutation[len(mutation)-1] != '\n' ||
		bytes.Count(mutation, []byte{'\n'}) != 1 {
		return ErrGitCommand
	}
	if _, err := session.writer.Write(mutation); err != nil {
		_ = session.finishLocked()
		return ErrGitCommand
	}
	session.runner.emitRefEvent("typed-mutation-write")
	if err := session.writeFrame("prepare\n", "prepare-write"); err != nil {
		_ = session.finishLocked()
		return err
	}
	if err := session.readAcknowledgement("prepare"); err != nil {
		// Git aborts and exits automatically when prepare cannot lock the ref.
		// Closing/waiting observes that terminal process; no explicit abort frame
		// may be written on this path.
		finishErr := session.finishLocked()
		if updateRefPrepareLockRejected(session.stderr.String()) {
			return ErrSecretRefConflict
		}
		if finishErr != nil {
			return finishErr
		}
		return err
	}
	session.locked = true
	session.runner.emitRefEvent("prepare-ok-locked")
	return nil
}

func updateRefPrepareLockRejected(stderr string) bool {
	return strings.HasPrefix(strings.TrimSpace(stderr), "fatal: prepare: cannot lock ref ")
}

func (session *updateRefSession) Commit() error {
	session.mu.Lock()
	defer session.mu.Unlock()
	if !session.live || !session.locked {
		return ErrGitCommand
	}
	session.commitWritten = true
	if err := session.writeFrame("commit\n", "commit-write"); err != nil {
		_ = session.finishLocked()
		return err
	}
	if err := session.readAcknowledgement("commit"); err != nil {
		_ = session.finishLocked()
		return ErrGitCommand
	}
	if err := session.finishLocked(); err != nil {
		return err
	}
	session.runner.emitRefEvent("commit-result")
	return nil
}

func (session *updateRefSession) Abort() error {
	session.mu.Lock()
	defer session.mu.Unlock()
	if !session.live {
		return nil
	}
	if !session.locked {
		return ErrGitCommand
	}
	if err := session.writeFrame("abort\n", "abort-write"); err != nil {
		_ = session.finishLocked()
		return err
	}
	if err := session.readAcknowledgement("abort"); err != nil {
		_ = session.finishLocked()
		return ErrGitCommand
	}
	return session.finishLocked()
}

func (session *updateRefSession) finish() error {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.finishLocked()
}

func (session *updateRefSession) finishLocked() error {
	if session.waited {
		return nil
	}
	session.waited = true
	_ = session.stdin.Close()
	err := session.cmd.Wait()
	session.cancel()
	session.live = false
	session.locked = false
	if err != nil {
		return mapGitError(err, session.stderr.String())
	}
	return nil
}

// profileAtRevision reads profile.json from one exact commit. ls-tree establishes
// whether the object is present before show reads it, so an initialized empty
// baseline remains distinguishable from a committed empty profile.
func (g gitRunner) profileAtRevision(ctx context.Context, revision string) (model.Profile, bool, error) {
	tree, err := g.run(ctx, "ls-tree", "-z", revision, "--", "profile.json")
	if err != nil {
		return model.Profile{}, false, err
	}
	if len(tree) == 0 {
		return model.Profile{}, false, nil
	}
	// Git's -z form is `<mode> <type> <oid>\tpath\x00`; do not accept an
	// unexpected path merely because a future call-site changed its argv.
	if !bytes.HasSuffix(tree, []byte("\tprofile.json\x00")) {
		return model.Profile{}, false, ErrGitCommand
	}
	payload, err := g.show(ctx, revision+":profile.json")
	if err != nil {
		return model.Profile{}, false, err
	}
	profile, err := UnmarshalProfile(payload)
	if err != nil {
		return model.Profile{}, false, err
	}
	return profile, true, nil
}
