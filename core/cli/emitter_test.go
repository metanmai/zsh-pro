package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"zsh-pro/core/activate"
	"zsh-pro/core/ir"
	"zsh-pro/core/model"
	"zsh-pro/core/shell/zsh"
	"zsh-pro/core/store"
	"zsh-pro/core/worktree"
)

type runtimeServiceSpy struct {
	credentials      map[string]model.ShellCredential
	prepare          model.PreparePullResult
	resolve          model.ResolveSharedResult
	acknowledgeToken model.ResolutionToken
}

func (s *runtimeServiceSpy) remember(name string, credential model.ShellCredential) {
	if s.credentials == nil {
		s.credentials = make(map[string]model.ShellCredential)
	}
	s.credentials[name] = credential
}

func (s *runtimeServiceSpy) Release(context.Context, model.ShellCredential, string) error {
	return nil
}

func (s *runtimeServiceSpy) ExecuteWorkflowMutation(_ context.Context, request worktree.WorkflowMutationRequest) (worktree.WorkflowMutationResult, error) {
	s.remember("mutate", request.Credential)
	return worktree.WorkflowMutationResult{Committed: true, Revision: 7}, nil
}

func (s *runtimeServiceSpy) RecoverWorkflowMutation(_ context.Context, request worktree.WorkflowMutationRequest) (worktree.WorkflowMutationResult, error) {
	s.remember("mutation-result", request.Credential)
	return worktree.WorkflowMutationResult{Committed: true, Revision: 7}, nil
}

func (s *runtimeServiceSpy) Attach(_ context.Context, request model.AttachRequest) (model.AttachResult, error) {
	s.remember("Attach", request.Credential)
	return model.AttachResult{Revision: 1, Attached: true}, nil
}

func (s *runtimeServiceSpy) Publish(_ context.Context, request model.PublishRequest) (model.PublishResult, error) {
	s.remember("Publish", request.Credential)
	return model.PublishResult{SharedRevision: 2}, nil
}

func (s *runtimeServiceSpy) PreparePull(_ context.Context, request model.PreparePullRequest) (model.PreparePullResult, error) {
	s.remember("Prepare", request.Credential)
	return s.prepare, nil
}

func (s *runtimeServiceSpy) Acknowledge(_ context.Context, request model.AcknowledgeRequest) (model.AcknowledgeResult, error) {
	s.remember("Acknowledge", request.Credential)
	s.acknowledgeToken = request.Token
	return model.AcknowledgeResult{AppliedRevision: request.Revision, Acknowledged: true}, nil
}

func (s *runtimeServiceSpy) ResolveShared(_ context.Context, request model.ResolveSharedRequest) (model.ResolveSharedResult, error) {
	s.remember("Resolve", request.Credential)
	return s.resolve, nil
}

type runtimeDecoderStub struct {
	snapshots map[string]model.LiveSnapshot
}

func (d runtimeDecoderStub) DecodeLiveSnapshot(frame []byte) (model.LiveSnapshot, error) {
	snapshot, ok := d.snapshots[string(frame)]
	if !ok {
		return model.LiveSnapshot{}, errors.New("unexpected bounded frame")
	}
	return snapshot, nil
}

type runtimeTransitionSpy struct {
	calls       int
	revision    uint64
	token       uint64
	fingerprint string
	source      []byte
}

type runtimeTokenSourceStub struct {
	token         model.ResolutionToken
	wantRevision  uint64
	wantTransport uint64
}

func (source runtimeTokenSourceStub) resolveRuntimeToken(_ context.Context, _, _ string, revision, transport uint64) (model.ResolutionToken, error) {
	if revision != source.wantRevision || transport != source.wantTransport {
		return "", errors.New("unexpected runtime token handle")
	}
	return source.token, nil
}

func (e *runtimeTransitionSpy) EmitRuntimeTransition(_ []activate.Op, _ []activate.Op, _, _ string, revision, token uint64, fingerprint string) ([]byte, error) {
	e.calls++
	e.revision = revision
	e.token = token
	e.fingerprint = fingerprint
	return append([]byte(nil), e.source...), nil
}

func runtimeTestCredential(t *testing.T) model.ShellCredential {
	t.Helper()
	capability, err := model.NewShellCapability(bytes.Repeat([]byte{0x5a}, model.ShellCapabilityBytes))
	if err != nil {
		t.Fatal(err)
	}
	return model.ShellCredential{ShellID: "shell-08", Capability: capability}
}

func TestRuntimeMutationFactoryBindsDescriptorRepository(t *testing.T) {
	constructor := reflect.TypeOf(NewRuntimeWorktreeFactory)
	if constructor.NumIn() != 4 {
		t.Fatal("runtime worktree factory lacks a descriptor-bound repository constructor")
	}
	ctx := context.Background()
	path := runtimeWorktreeTestRoot(t)
	provider := zsh.Provider{}
	repo, err := store.New(path, provider, runtimeRaceVaultSeeder{})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Init(ctx); err != nil {
		t.Fatal(err)
	}
	base, err := repo.ResolveWorktreeRevision(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	document := model.NewCommittedWorktree(model.Profile{}, model.LiveProjection{})
	commit, err := repo.CommitWorktree(ctx, "main", base, document, "descriptor mutation fixture")
	if err != nil || !commit.Committed {
		t.Fatalf("fixture commit = (%#v, %v)", commit, err)
	}
	state, err := worktree.OpenStateStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = state.Close() }()
	service, err := worktree.NewService(state, worktree.NewRegistry(provider), repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Materialize(ctx, "main", commit.OID, document); err != nil {
		t.Fatal(err)
	}
	root, err := secureRuntimeRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	factory := NewRuntimeWorktreeFactory(provider, provider, provider, testRuntimeRepository)
	bound, closer, err := factory.Bind(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closer.Close() }()
	renamed := path + "-authenticated"
	if err := os.Rename(path, renamed); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	credential := runtimeTestCredential(t)
	attached, err := bound.Attach(ctx, credential, runtimeAttachRequest{
		mode: runtimeAttachCommit, operationID: "attach-descriptor", current: []byte("ZP_LIVE_SNAPSHOT\x001\x00E\x00"),
	})
	if err != nil || !attached.result.Attached {
		t.Fatalf("descriptor attachment failed: %v", err)
	}
	request := runtimeAttachRequest{mode: runtimeAttachMutate, operationID: "create-descriptor",
		mutation: worktree.WorkflowMutationRequest{Kind: worktree.MutationCheckout, Create: true, Branch: "descriptor-branch"},
	}
	want := worktree.WorkflowMutationResult{Committed: true, Revision: attached.result.Revision}
	mutated, err := bound.Attach(ctx, credential, request)
	if err != nil || mutated.mutation != want {
		t.Fatalf("descriptor mutation = (%#v, %v), want %#v", mutated.mutation, err, want)
	}
	request.mode = runtimeAttachMutationResult
	recovered, err := bound.Attach(ctx, credential, request)
	if err != nil || recovered.mutation != want {
		t.Fatalf("descriptor recovery = (%#v, %v), want %#v", recovered.mutation, err, want)
	}
	other := credential
	other.ShellID = "other-shell"
	if _, err := bound.Attach(ctx, other, runtimeAttachRequest{
		mode: runtimeAttachCommit, operationID: "attach-other", current: []byte("ZP_LIVE_SNAPSHOT\x001\x00E\x00"),
	}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []runtimeAttachMode{runtimeAttachMutate, runtimeAttachMutationResult} {
		replay := request
		replay.mode, replay.mutation.Branch = mode, "wrong-branch-canary"
		if result, err := bound.Attach(ctx, credential, replay); !errors.Is(err, worktree.ErrOperationReplay) || result.mutation.Committed {
			t.Fatalf("mismatched %s replay = (%#v, %v)", mode, result.mutation, err)
		}
	}
	wrongCapability, err := model.NewShellCapability(bytes.Repeat([]byte{0xde}, model.ShellCapabilityBytes))
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []model.ShellCredential{
		{ShellID: credential.ShellID, Capability: wrongCapability},
		{ShellID: "unknown-shell", Capability: credential.Capability},
	} {
		if result, err := bound.Attach(ctx, item, request); !errors.Is(err, worktree.ErrUnauthorized) || result.mutation.Committed {
			t.Fatalf("unauthorized recovery = (%#v, %v)", result.mutation, err)
		}
	}
	guessed := request
	guessed.operationID = "guessed-descriptor"
	for _, check := range []struct {
		request    runtimeAttachRequest
		credential model.ShellCredential
	}{{request, other}, {guessed, credential}} {
		if result, err := bound.Attach(ctx, check.credential, check.request); err != nil || result.mutation != (worktree.WorkflowMutationResult{}) {
			t.Fatalf("unknown receipt lookup = (%#v, %v)", result.mutation, err)
		}
	}
	original, err := store.New(renamed, provider, runtimeRaceVaultSeeder{})
	if err != nil {
		t.Fatal(err)
	}
	if oid, err := original.ResolveWorktreeRevision(ctx, "descriptor-branch"); err != nil || oid != commit.OID {
		t.Fatalf("authenticated repository branch = (%q, %v)", oid, err)
	}
	if entries, err := os.ReadDir(path); err != nil || len(entries) != 0 {
		t.Fatalf("runtime repository touched replacement path: %v, %v", entries, err)
	}
}

func TestRuntimeWorktreeContractHasExactlyFiveCredentialForwardingOperations(t *testing.T) {
	typeOfRuntime := reflect.TypeOf((*RuntimeWorktree)(nil)).Elem()
	want := map[string]bool{"Attach": true, "Publish": true, "Prepare": true, "Acknowledge": true, "Resolve": true}
	if typeOfRuntime.NumMethod() != len(want) {
		t.Fatalf("RuntimeWorktree has %d methods, want exactly five", typeOfRuntime.NumMethod())
	}
	credentialType := reflect.TypeOf(model.ShellCredential{})
	for index := 0; index < typeOfRuntime.NumMethod(); index++ {
		method := typeOfRuntime.Method(index)
		if !want[method.Name] {
			t.Fatalf("unexpected runtime method %q", method.Name)
		}
		if method.Type.NumIn() < 2 || method.Type.In(1) != credentialType {
			t.Fatalf("runtime method %s does not accept ShellCredential immediately after context", method.Name)
		}
		delete(want, method.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing runtime methods: %v", want)
	}
}

func TestRuntimePatchMetadataIsFixedSizeAndValueFree(t *testing.T) {
	metadataType := reflect.TypeOf(RuntimePatchMetadata{})
	for index := 0; index < metadataType.NumField(); index++ {
		field := metadataType.Field(index)
		switch field.Type.Kind() {
		case reflect.Uint64:
		case reflect.Array:
			if field.Type.Len() != sha256.Size || field.Type.Elem().Kind() != reflect.Uint8 {
				t.Fatalf("metadata field %s is not a SHA-256-sized byte array: %s", field.Name, field.Type)
			}
		default:
			t.Fatalf("metadata field %s can carry arbitrary values: %s", field.Name, field.Type)
		}
	}
	canary := "private-runtime-source-canary"
	payload := runtimePatchPayload{transition: true, source: []byte(canary)}
	encodedMetadata, err := json.Marshal(payload.metadata)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encodedMetadata, []byte(canary)) {
		t.Fatalf("private source escaped through public metadata: %s", encodedMetadata)
	}
	payloadType := reflect.TypeOf(payload)
	for index := 0; index < payloadType.NumField(); index++ {
		if payloadType.Field(index).PkgPath == "" {
			t.Fatalf("private runtime payload field became exported: %s", payloadType.Field(index).Name)
		}
	}
}

func TestRuntimeWorktreeForwardsCredentialUnchangedAndKeepsSourcePrivate(t *testing.T) {
	credential := runtimeTestCredential(t)
	before := model.LiveSnapshot{States: []model.LiveIdentityState{{
		Identity: model.Identity{Kind: model.LiveEnv, Name: "ZP08_RUNTIME"},
		Value:    model.ScalarLiveValue("before"),
	}}}
	after := model.LiveSnapshot{States: []model.LiveIdentityState{{
		Identity: model.Identity{Kind: model.LiveEnv, Name: "ZP08_RUNTIME"},
		Value:    model.ScalarLiveValue("after"),
	}}}
	change := model.LiveChange{Kind: model.LiveUpdate, Identity: after.States[0].Identity, Value: model.CloneLiveValue(after.States[0].Value)}
	service := &runtimeServiceSpy{
		prepare: model.PreparePullResult{PendingRevision: 7, Token: model.ResolutionToken("pull:0123456789abcdef0123456789abcdef"), Changes: []model.LiveChange{change}},
		resolve: model.ResolveSharedResult{PendingRevision: 8, Token: model.ResolutionToken("resolve:fedcba9876543210fedcba9876543210"), Changes: []model.LiveChange{change}},
	}
	emitter := &runtimeTransitionSpy{source: []byte("private-runtime-source-canary")}
	runtime := &runtimeWorktreeAdapter{
		service: service,
		decoder: runtimeDecoderStub{snapshots: map[string]model.LiveSnapshot{
			"before": before,
			"after":  after,
		}},
		emitter: emitter,
		tokenSource: runtimeTokenSourceStub{
			token:         service.prepare.Token,
			wantRevision:  7,
			wantTransport: runtimeTransitionToken(service.prepare.Token),
		},
	}
	ctx := context.Background()
	attachResponse, err := runtime.Attach(ctx, credential, runtimeAttachRequest{mode: runtimeAttachCommit, operationID: "attach-08", current: []byte("before")})
	if err != nil {
		t.Fatal(err)
	}
	if !attachResponse.result.Attached || !reflect.DeepEqual(attachResponse.credential, credential) {
		t.Fatalf("private attach response mismatch: %#v", attachResponse)
	}
	if _, err := runtime.Publish(ctx, credential, "publish-08", 1, before, []byte("after")); err != nil {
		t.Fatal(err)
	}
	preparePayload, err := runtime.Prepare(ctx, credential, "prepare-08", 1, []byte("before"), "__zp08_apply", "__zp08_reverse")
	if err != nil {
		t.Fatal(err)
	}
	if !preparePayload.transition || string(preparePayload.source) != string(emitter.source) || preparePayload.metadata.Revision != 7 || preparePayload.metadata.ChangeCount != 1 {
		t.Fatalf("private prepare payload mismatch: %#v", preparePayload)
	}
	if _, err := runtime.Acknowledge(ctx, credential, "ack-08", 7, runtimeTransitionToken(service.prepare.Token), []byte("after")); err != nil {
		t.Fatal(err)
	}
	if service.acknowledgeToken != service.prepare.Token {
		t.Fatalf("durable transport handle did not recover the opaque Service token: got %q want %q", service.acknowledgeToken, service.prepare.Token)
	}
	resolvePayload, err := runtime.Resolve(ctx, credential, "resolve-08", before.States[0].Identity, service.resolve.Token, []byte("before"), "__zp08_apply_2", "__zp08_reverse_2")
	if err != nil {
		t.Fatal(err)
	}
	if !resolvePayload.transition || resolvePayload.metadata.Revision != 8 {
		t.Fatalf("private resolve payload mismatch: %#v", resolvePayload)
	}
	for _, name := range []string{"Attach", "Publish", "Prepare", "Acknowledge", "Resolve"} {
		if got := service.credentials[name]; !reflect.DeepEqual(got, credential) {
			t.Fatalf("%s credential changed across adapter boundary: got %#v want %#v", name, got, credential)
		}
	}
	if emitter.token == 0 || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(emitter.fingerprint) {
		t.Fatalf("invalid value-free transition metadata: token=%d fingerprint=%q", emitter.token, emitter.fingerprint)
	}
}

func TestRuntimePrepareAtHeadIsExactNoOp(t *testing.T) {
	service := &runtimeServiceSpy{}
	emitter := &runtimeTransitionSpy{source: []byte("must-not-emit")}
	runtime := &runtimeWorktreeAdapter{
		service: service,
		decoder: runtimeDecoderStub{snapshots: map[string]model.LiveSnapshot{"empty": {}}},
		emitter: emitter,
	}
	payload, err := runtime.Prepare(context.Background(), runtimeTestCredential(t), "at-head-08", 4, []byte("empty"), "__zp08_apply", "__zp08_reverse")
	if err != nil {
		t.Fatal(err)
	}
	if payload.transition || len(payload.source) != 0 || payload.metadata != (RuntimePatchMetadata{}) || emitter.calls != 0 {
		t.Fatalf("at-head prepare was not an exact no-op: payload=%#v calls=%d", payload, emitter.calls)
	}
}

func TestRuntimePreparePendingEmptyEmitsMetadataOnlyTransition(t *testing.T) {
	service := &runtimeServiceSpy{prepare: model.PreparePullResult{
		PendingRevision: 11,
		Token:           model.ResolutionToken("pull:11111111111111111111111111111111"),
	}}
	emitter := &runtimeTransitionSpy{source: []byte("metadata-only-envelope")}
	runtime := &runtimeWorktreeAdapter{
		service: service,
		decoder: runtimeDecoderStub{snapshots: map[string]model.LiveSnapshot{"empty": {}}},
		emitter: emitter,
	}
	payload, err := runtime.Prepare(context.Background(), runtimeTestCredential(t), "pending-empty-08", 10, []byte("empty"), "__zp08_apply", "__zp08_reverse")
	if err != nil {
		t.Fatal(err)
	}
	if !payload.transition || string(payload.source) != "metadata-only-envelope" || payload.metadata.Revision != 11 || payload.metadata.ChangeCount != 0 || emitter.calls != 1 {
		t.Fatalf("pending empty prepare did not emit metadata-only transition: payload=%#v calls=%d", payload, emitter.calls)
	}
}

func TestRuntimeWorktreeFactoryBindsCanonicalDescriptorAndOwnsOnlyDuplicate(t *testing.T) {
	base := t.TempDir()
	rootPath := filepath.Join(base, "repo")
	if err := os.Mkdir(rootPath, 0o700); err != nil {
		t.Fatal(err)
	}
	state, err := worktree.OpenStateStore(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	service, err := worktree.NewService(state, worktree.NewRegistry(zsh.Provider{}))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Materialize(context.Background(), "main", strings.Repeat("a", 40), model.NewCommittedWorktree(model.Profile{}, model.LiveProjection{})); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	repository, err := os.Open(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	runtimeRoot := &RuntimeRoot{repository: repository}
	t.Cleanup(func() { _ = runtimeRoot.Close() })
	factory := NewRuntimeWorktreeFactory(zsh.Provider{}, zsh.Provider{}, zsh.Provider{}, testRuntimeRepository)
	bound, closer, err := factory.Bind(runtimeRoot)
	if err != nil {
		t.Fatal(err)
	}
	if bound == nil || closer == nil {
		t.Fatal("factory returned an incomplete descriptor-bound runtime")
	}

	originalPath := filepath.Join(base, "authenticated-original")
	if err := os.Rename(rootPath, originalPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(rootPath, 0o700); err != nil {
		t.Fatal(err)
	}
	emptyFrame := []byte("ZP_LIVE_SNAPSHOT\x001\x00E\x00")
	response, err := bound.Attach(context.Background(), runtimeTestCredential(t), runtimeAttachRequest{mode: runtimeAttachCommit, operationID: "descriptor-attach-08", current: emptyFrame})
	if err != nil {
		t.Fatalf("bound runtime followed replaced path instead of authenticated descriptor: %v", err)
	}
	if !response.result.Attached {
		t.Fatalf("canonical descriptor state was not observed: %#v", response.result)
	}
	afterFrame := []byte("ZP_LIVE_SNAPSHOT\x001\x00R\x00env\x00ZP08_BOUND\x00exported\x001\x00after\x00E\x00")
	published, err := bound.Publish(context.Background(), response.credential, "descriptor-publish-08", response.result.Revision, model.LiveSnapshot{}, afterFrame)
	if err != nil {
		t.Fatal(err)
	}
	if published.SharedRevision != 2 {
		t.Fatalf("descriptor-bound publish revision = %d, want 2", published.SharedRevision)
	}
	pending, err := bound.Prepare(context.Background(), response.credential, "descriptor-prepare-08", response.result.Revision, afterFrame, "__zp08_apply", "__zp08_reverse")
	if err != nil {
		t.Fatal(err)
	}
	if !pending.transition || pending.metadata.Revision != 2 || pending.metadata.Token == 0 {
		t.Fatalf("descriptor-bound prepare did not create a durable token handle: %#v", pending)
	}
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.Stat(); err != nil {
		t.Fatalf("bound closer closed caller-owned RuntimeRoot descriptor: %v", err)
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("bound closer is not exactly-once/idempotent: %v", err)
	}
	rebound, reboundCloser, err := factory.Bind(runtimeRoot)
	if err != nil {
		t.Fatal(err)
	}
	acknowledged, err := rebound.Acknowledge(context.Background(), response.credential, "descriptor-ack-08", pending.metadata.Revision, pending.metadata.Token, afterFrame)
	if err != nil {
		t.Fatalf("newly bound operation could not reverse the durable uint64 token handle: %v", err)
	}
	if !acknowledged.Acknowledged || acknowledged.AppliedRevision != pending.metadata.Revision {
		t.Fatalf("rebound acknowledgement mismatch: %#v", acknowledged)
	}
	replayed, err := rebound.Acknowledge(context.Background(), response.credential, "descriptor-ack-08", pending.metadata.Revision, pending.metadata.Token, afterFrame)
	if err != nil || replayed != acknowledged {
		t.Fatalf("acknowledgement replay = (%#v, %v), want %#v", replayed, err, acknowledged)
	}
	wrongCapability, err := model.NewShellCapability(bytes.Repeat([]byte{0xcd}, model.ShellCapabilityBytes))
	if err != nil {
		t.Fatal(err)
	}
	wrongShell := response.credential
	wrongShell.Capability = wrongCapability
	for _, test := range []struct {
		credential model.ShellCredential
		operation  string
		token      uint64
		snapshot   []byte
	}{
		{wrongShell, "descriptor-ack-08", pending.metadata.Token, afterFrame},
		{response.credential, "guessed-ack-08", pending.metadata.Token, afterFrame},
		{response.credential, "descriptor-ack-08", pending.metadata.Token ^ 1, afterFrame},
		{response.credential, "descriptor-ack-08", pending.metadata.Token, emptyFrame},
	} {
		got, err := rebound.Acknowledge(context.Background(), test.credential, test.operation, pending.metadata.Revision, test.token, test.snapshot)
		if err == nil || got.Acknowledged {
			t.Fatal("acknowledgement accepted mismatched replay authority")
		}
	}
	if err := reboundCloser.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeWorktreeFactoryRejectsMissingOrTypedNilDependencies(t *testing.T) {
	var nilDecoder *zsh.Provider
	var nilEmitter *zsh.Provider
	var nilPolicy *zsh.Provider
	root := &RuntimeRoot{}
	for _, factory := range []RuntimeWorktreeFactory{
		{},
		NewRuntimeWorktreeFactory(nilDecoder, zsh.Provider{}, zsh.Provider{}, testRuntimeRepository),
		NewRuntimeWorktreeFactory(zsh.Provider{}, nilEmitter, zsh.Provider{}, testRuntimeRepository),
		NewRuntimeWorktreeFactory(zsh.Provider{}, zsh.Provider{}, nilPolicy, testRuntimeRepository),
		NewRuntimeWorktreeFactory(zsh.Provider{}, zsh.Provider{}, zsh.Provider{}, nil),
	} {
		if runtime, closer, err := factory.Bind(root); err == nil || runtime != nil || closer != nil {
			t.Fatalf("invalid factory escaped: runtime=%#v closer=%#v err=%v", runtime, closer, err)
		}
	}
}

func testRuntimeRepository(root *RuntimeRoot) (worktree.Repository, error) {
	repository, vaultParent := root.Files()
	return store.NewRuntime(repository, vaultParent, zsh.Provider{})
}

const transitionProfileA = `
export ZP_A_ONLY=from-a
alias zp_a_only='print -r -- A'
zp_a_only_fn() { print -r -- A }
setopt extendedglob
export PATH=/zp-a/bin:$PATH
`

const transitionProfileB = `
export ZP_B_ONLY=from-b
alias zp_b_only='print -r -- B'
zp_b_only_fn() { print -r -- B }
export PATH=/zp-b/bin:$PATH
`

const runtimeSecretFixture = "phase5-runtime-fixture"

type secretProfileStore struct {
	profile model.Profile
	current string
}

func (s *secretProfileStore) Branches(context.Context) ([]string, error) { return nil, nil }
func (s *secretProfileStore) Current() string                            { return s.current }
func (s *secretProfileStore) Checkout(context.Context, string) error     { return nil }
func (s *secretProfileStore) Read(context.Context, string) (model.Profile, error) {
	return s.profile, nil
}

type targetOnlyStore struct {
	profiles     map[string]model.Profile
	checkouts    []string
	reads        []string
	current      string
	currentCalls int
}

func (s *targetOnlyStore) Branches(context.Context) ([]string, error) { return nil, nil }

func (s *targetOnlyStore) Current() string {
	s.currentCalls++
	return s.current
}

func (s *targetOnlyStore) Checkout(_ context.Context, name string) error {
	if _, ok := s.profiles[name]; !ok {
		return errors.New("fixture profile unavailable")
	}
	s.checkouts = append(s.checkouts, name)
	return nil
}

func (s *targetOnlyStore) Read(_ context.Context, name string) (model.Profile, error) {
	p, ok := s.profiles[name]
	if !ok {
		return model.Profile{}, errors.New("fixture profile unavailable")
	}
	s.reads = append(s.reads, name)
	return p, nil
}

type deterministicSecretResolver struct {
	kind   model.SecretRefKind
	values map[string]string
	err    error
}

func (r deterministicSecretResolver) Kind() model.SecretRefKind { return r.kind }

func (r deterministicSecretResolver) Retrieve(key string) (string, error) {
	if r.err != nil {
		return "", r.err
	}
	value, ok := r.values[key]
	if !ok {
		return "", errors.New("fixture resolver key unavailable")
	}
	return value, nil
}

type statefulSecretResolver struct {
	kind      model.SecretRefKind
	values    map[string]string
	available bool
	calls     []string
}

func (r *statefulSecretResolver) Kind() model.SecretRefKind { return r.kind }

func (r *statefulSecretResolver) Retrieve(key string) (string, error) {
	r.calls = append(r.calls, key)
	if !r.available {
		return "", errors.New("fixture resolver unavailable")
	}
	value, ok := r.values[key]
	if !ok {
		return "", errors.New("fixture resolver key unavailable")
	}
	return value, nil
}

func newSecretRuntimeEmitter(s Store, resolver SecretResolver) Emitter {
	return NewRuntimeEmitter(s, zsh.Provider{}, resolver)
}

func redactedSecretProfile() model.Profile {
	return model.Profile{Entries: []model.Entry{{
		Text:                    "ZP_RUNTIME_SECRET='<zsh-pro secret file:runtime-fixture>'",
		Value:                   "'<zsh-pro secret file:runtime-fixture>'",
		Category:                model.CatSecrets,
		Kind:                    model.KindAssignment,
		Names:                   []string{"ZP_RUNTIME_SECRET"},
		Exported:                true,
		Managed:                 true,
		StructuralFidelityKnown: true,
		Secret:                  &model.SecretRef{Kind: model.SecretRefFile, Key: "runtime-fixture"},
		ValueMode:               model.ValueModeUnsupported,
	}}}
}

func TestRuntimeEmitterResolvesSecretRefBeforeBuild(t *testing.T) {
	realZsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed")
	}
	ctx := context.Background()
	profile := redactedSecretProfile()
	backingStore := &secretProfileStore{profile: profile}
	resolver := deterministicSecretResolver{
		kind:   model.SecretRefFile,
		values: map[string]string{"runtime-fixture": runtimeSecretFixture},
	}

	source, err := newSecretRuntimeEmitter(backingStore, resolver).Emit(ctx, "apply", "main")
	if err != nil {
		t.Fatal("secret-backed profile did not emit")
	}
	if !strings.Contains(source, "ZP_RUNTIME_SECRET") {
		t.Fatal("resolved secret assignment was omitted from emitted source")
	}

	dir := t.TempDir()
	loaderPath := filepath.Join(dir, "loader.zsh")
	if err := os.WriteFile(loaderPath, []byte((zsh.Provider{}).HookScript()), 0o600); err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(dir, "secret-apply.zsh")
	if err := os.WriteFile(sourcePath, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(realZsh, "-f", "-c", `source "$1"; source "$2"; [[ "${ZP_RUNTIME_SECRET-}" == "$3" ]]`, "zsh-pro-secret-test", loaderPath, sourcePath, runtimeSecretFixture)
	if err := cmd.Run(); err != nil {
		t.Fatal("resolved secret assignment did not reach the live shell")
	}

	persisted := backingStore.profile.Entries[0]
	if persisted.RuntimeValue != nil || persisted.ValueMode != model.ValueModeUnsupported || persisted.Value == "" {
		t.Fatal("runtime resolution mutated the redacted stored profile")
	}
}

func TestRuntimeEmitterSecretResolverFailuresEmitNothing(t *testing.T) {
	ctx := context.Background()
	resolverFailure := errors.New("fixture resolver failed")
	for _, tc := range []struct {
		name     string
		resolver SecretResolver
	}{
		{name: "missing resolver"},
		{name: "kind mismatch", resolver: deterministicSecretResolver{kind: model.SecretRefKeychain, values: map[string]string{"runtime-fixture": runtimeSecretFixture}}},
		{name: "missing key", resolver: deterministicSecretResolver{kind: model.SecretRefFile, values: map[string]string{}}},
		{name: "resolver error", resolver: deterministicSecretResolver{kind: model.SecretRefFile, err: resolverFailure}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, err := newSecretRuntimeEmitter(&secretProfileStore{profile: redactedSecretProfile()}, tc.resolver).Emit(ctx, "apply", "main")
			if err == nil {
				t.Fatal("resolver failure unexpectedly emitted source")
			}
			if source != "" {
				t.Fatal("resolver failure returned partial source")
			}
			if strings.Contains(err.Error(), runtimeSecretFixture) || strings.Contains(err.Error(), resolverFailure.Error()) {
				t.Fatal("resolver failure disclosed fixture data")
			}
		})
	}
}

func TestRuntimeEmitterApplyUsesOnlyTargetAndRetainsTargetReverse(t *testing.T) {
	realZsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed")
	}
	ctx := context.Background()
	s := &targetOnlyStore{
		profiles: map[string]model.Profile{
			"main": transitionProfile(t, transitionProfileA),
			"B":    transitionProfile(t, transitionProfileB),
		},
		current: "B",
	}

	source, err := NewRuntimeEmitter(s, zsh.Provider{}).Emit(ctx, "apply", "main")
	if err != nil {
		t.Fatalf("Emit(apply, main): %v", err)
	}
	if s.currentCalls != 0 {
		t.Fatalf("apply consulted Store.Current %d times, want target-only emission", s.currentCalls)
	}
	if got := strings.Join(s.checkouts, ","); got != "main" {
		t.Fatalf("validated profiles = %q, want main", got)
	}
	if got := strings.Join(s.reads, ","); got != "main" {
		t.Fatalf("read profiles = %q, want main", got)
	}
	assertPairedApplySource(t, source)

	dir := t.TempDir()
	loaderPath := filepath.Join(dir, "loader.zsh")
	if err := os.WriteFile(loaderPath, []byte((zsh.Provider{}).HookScript()), 0o600); err != nil {
		t.Fatal(err)
	}
	sourcePath := writeTransitionSource(t, dir, "main-apply.zsh", source)
	cmd := exec.Command(realZsh, "-f", "-c", `
typeset -g ZP_BASE_PATH="$PATH"
source "$1"
source "$2"
[[ "$ZP_A_ONLY" == from-a ]] || exit 10
[[ -n "${ZP_ACTIVE_REVERSE_FN-}" && ${+functions[$ZP_ACTIVE_REVERSE_FN]} == 1 ]] || exit 11
typeset -g +x ZP_ACTIVE_PROFILE=main
export ZSHPRO_PROFILE=main
deactivate
[[ -z "${ZP_A_ONLY+x}" ]] || exit 12
`, "zsh-pro-target-only-test", loaderPath, sourcePath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("target reverse did not clean target state: %v\n%s", err, out)
	}
}

func TestRuntimeEmitterSwitchDoesNotResolveAnActiveSecretAgain(t *testing.T) {
	ctx := context.Background()
	s := &targetOnlyStore{
		profiles: map[string]model.Profile{
			"secret": redactedSecretProfile(),
			"B":      transitionProfile(t, transitionProfileB),
		},
		current: "secret",
	}
	resolver := &statefulSecretResolver{
		kind:      model.SecretRefFile,
		values:    map[string]string{"runtime-fixture": runtimeSecretFixture},
		available: true,
	}
	r := newSecretRuntimeEmitter(s, resolver)
	secretSource, err := r.Emit(ctx, "apply", "secret")
	if err != nil {
		t.Fatalf("secret activation emit: %v", err)
	}
	assertPairedApplySource(t, secretSource)

	resolver.available = false
	bSource, err := r.Emit(ctx, "apply", "B")
	if err != nil {
		t.Fatalf("switch target emission re-resolved the active secret: %v", err)
	}
	assertPairedApplySource(t, bSource)
	if got := strings.Join(resolver.calls, ","); got != "runtime-fixture" {
		t.Fatalf("resolver calls = %q, want only the initial target secret", got)
	}
	if s.currentCalls != 0 {
		t.Fatalf("switch consulted Store.Current %d times, which can reintroduce active-secret resolution", s.currentCalls)
	}
	if got := strings.Join(s.reads, ","); got != "secret,B" {
		t.Fatalf("read profiles = %q, want secret then new target only", got)
	}
}

func TestRuntimeEmitterEmitsCompleteTransitionSource(t *testing.T) {
	ctx := context.Background()
	s := newTransitionStore(t, ctx)
	r := NewRuntimeEmitter(s, zsh.Provider{})

	for _, name := range []string{"main", "B"} {
		source, err := r.Emit(ctx, "apply", name)
		if err != nil {
			t.Fatalf("Emit(apply, %s): %v", name, err)
		}
		assertPairedApplySource(t, source)
	}
}

func TestRuntimeEmitterPreservesUserFunctionsAndScrubsResolvedSecrets(t *testing.T) {
	realZsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed")
	}
	ctx := context.Background()
	profile := redactedSecretProfile()
	source, err := newSecretRuntimeEmitter(
		&secretProfileStore{profile: profile},
		deterministicSecretResolver{kind: model.SecretRefFile, values: map[string]string{"runtime-fixture": runtimeSecretFixture}},
	).Emit(ctx, "apply", "secret")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(source, "zp_apply()") || strings.Contains(source, "zp_deactivate()") || strings.Contains(source, "zp_capture_scalar()") || strings.Contains(source, "zp_restore_scalar()") {
		t.Fatalf("runtime payload retained a generic helper name:\n%s", source)
	}
	dir := t.TempDir()
	loaderPath := filepath.Join(dir, "loader.zsh")
	if err := os.WriteFile(loaderPath, []byte((zsh.Provider{}).HookScript()), 0o600); err != nil {
		t.Fatal(err)
	}
	sourcePath := writeTransitionSource(t, dir, "secret-apply.zsh", source)
	body := `
source "$1"
zp_apply() { print -r -- user-apply; }
zp_deactivate() { print -r -- user-deactivate; }
zp_capture_scalar() { print -r -- user-capture; }
zp_restore_scalar() { print -r -- user-restore; }
before_apply="${functions[zp_apply]}"
before_deactivate="${functions[zp_deactivate]}"
before_capture="${functions[zp_capture_scalar]}"
before_restore="${functions[zp_restore_scalar]}"
source "$2"
[[ "${ZP_RUNTIME_SECRET-}" == "$3" ]] || exit 10
[[ "${functions[zp_apply]}" == "$before_apply" ]] || exit 11
[[ "${functions[zp_deactivate]}" == "$before_deactivate" ]] || exit 12
[[ "${functions[zp_capture_scalar]}" == "$before_capture" ]] || exit 13
[[ "${functions[zp_restore_scalar]}" == "$before_restore" ]] || exit 14
[[ -n "${ZP_ACTIVE_REVERSE_FN-}" && ${+functions[$ZP_ACTIVE_REVERSE_FN]} == 1 ]] || exit 15
[[ "${functions[$ZP_ACTIVE_REVERSE_FN]}" == *ZP_RUNTIME_SECRET* ]] || exit 16
[[ -z "${REPLY+x}" ]] || exit 17
for parameter_name in ${(k)parameters}; do
  case "$parameter_name" in
    ZP_APPLIED_SCALAR_*) exit 18 ;;
  esac
done
for function_name in ${(k)functions}; do
  case "$function_name" in
    __zp_apply_*) exit 19 ;;
    __zp_deactivate_*) [[ "$function_name" == "$ZP_ACTIVE_REVERSE_FN" ]] || exit 20 ;;
  esac
done
typeset -g +x ZP_ACTIVE_PROFILE=secret
export ZSHPRO_PROFILE=secret
deactivate
[[ -z "${ZP_RUNTIME_SECRET+x}" && -z "${ZP_ACTIVE_REVERSE_FN+x}" && -z "${REPLY+x}" ]] || exit 21
[[ -z "${ZP_ACTIVE_PROFILE+x}" && -z "${ZSHPRO_PROFILE+x}" ]] || exit 22
[[ "${functions[zp_apply]}" == "$before_apply" ]] || exit 23
[[ "${functions[zp_deactivate]}" == "$before_deactivate" ]] || exit 24
[[ "${functions[zp_capture_scalar]}" == "$before_capture" ]] || exit 25
[[ "${functions[zp_restore_scalar]}" == "$before_restore" ]] || exit 26
for parameter_name in ${(k)parameters}; do
  case "$parameter_name" in
    ZP_APPLIED_SCALAR_*) exit 27 ;;
  esac
done
for function_name in ${(k)functions}; do
  case "$function_name" in
    __zp_apply_*|__zp_deactivate_*) exit 28 ;;
  esac
  [[ "${functions[$function_name]}" != *"$3"* ]] || exit 29
done
`
	cmd := exec.Command(realZsh, "-f", "-c", body, "zsh-pro-runtime-secret-test", loaderPath, sourcePath, runtimeSecretFixture)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("runtime payload did not preserve user functions or scrub secret state: %v\n%s", err, out)
	}
}

func TestRuntimeEmitterFailedSwitchScrubsResolvedSecretPayload(t *testing.T) {
	realZsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed")
	}
	source, err := newSecretRuntimeEmitter(
		&secretProfileStore{profile: redactedSecretProfile()},
		deterministicSecretResolver{kind: model.SecretRefFile, values: map[string]string{"runtime-fixture": runtimeSecretFixture}},
	).Emit(context.Background(), "apply", "secret")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	runtimeRoot := filepath.Join(dir, "runtime")
	if err := os.Mkdir(runtimeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	loaderPath := filepath.Join(dir, "loader.zsh")
	if err := os.WriteFile(loaderPath, []byte((zsh.Provider{}).HookScript()), 0o600); err != nil {
		t.Fatal(err)
	}
	secretPath := writeTransitionSource(t, dir, "secret-apply.zsh", source)
	bPath := writeTransitionSource(t, dir, "bad-apply.zsh", `
__zp_deactivate_bad() { unset ZP_FAILED_TARGET; }
__zp_apply_bad() { export ZP_FAILED_TARGET=1; return 9; }
_zp_run_payload __zp_apply_bad __zp_deactivate_bad
`)
	shim := filepath.Join(dir, "zsh-pro")
	writeEmitterRuntimeShim(t, shim, "#!/bin/sh\ncase \"$1:$2:$3\" in\nemit:apply:B) cat \"$ZP_APPLY_B\" ;;\n*) exit 64 ;;\nesac\n")
	body := `
source "$1"
typeset -g ZP_BASE_PATH="$PATH"
source "$2"
typeset -g +x ZP_ACTIVE_PROFILE=secret
export ZSHPRO_PROFILE=secret
activate B
[[ "$ZP_LAST_RUNTIME_STATUS" -ne 0 ]] || exit 10
[[ -z "${ZP_RUNTIME_SECRET+x}" && -z "${ZP_FAILED_TARGET+x}" ]] || exit 11
[[ -z "${ZP_ACTIVE_PROFILE+x}" && -z "${ZSHPRO_PROFILE+x}" && -z "${ZP_ACTIVE_REVERSE_FN+x}" ]] || exit 12
for function_name in ${(k)functions}; do
  case "$function_name" in
    __zp_apply_*|__zp_deactivate_*) exit 13 ;;
  esac
  [[ "${functions[$function_name]}" != *"$3"* ]] || exit 14
done
`
	cmd := exec.Command(realZsh, "-f", "-c", body, "zsh-pro-secret-switch-test", loaderPath, secretPath, runtimeSecretFixture)
	cmd.Env = transitionEnv(
		"PATH="+dir+":"+os.Getenv("PATH"),
		"ZSHPRO_HOME="+runtimeRoot,
		"ZP_APPLY_B="+bPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed switch retained resolved secret source: %v\n%s", err, out)
	}
}

func TestRuntimePayloadCollisionLeavesPreexistingFunctionUntouched(t *testing.T) {
	realZsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed")
	}
	names := runtimeFunctionNames{apply: "__zp_apply_collision", deactivate: "__zp_deactivate_collision"}
	payload := runtimeApplyPayload(
		"__zp_deactivate_collision() { export ZP_COLLISION_TARGET=reverse; }\n",
		"__zp_apply_collision() { export ZP_COLLISION_TARGET=apply; }\n",
		names,
	)
	dir := t.TempDir()
	loaderPath := filepath.Join(dir, "loader.zsh")
	if err := os.WriteFile(loaderPath, []byte((zsh.Provider{}).HookScript()), 0o600); err != nil {
		t.Fatal(err)
	}
	payloadPath := writeTransitionSource(t, dir, "collision.zsh", payload)
	body := `
source "$1"
__zp_apply_collision() { print -r -- user-function; }
before="${functions[__zp_apply_collision]}"
if source "$2"; then exit 10; fi
[[ "${functions[__zp_apply_collision]}" == "$before" ]] || exit 11
[[ -z "${ZP_COLLISION_TARGET+x}" ]] || exit 12
[[ ${+functions[__zp_deactivate_collision]} == 0 ]] || exit 13
`
	cmd := exec.Command(realZsh, "-f", "-c", body, "zsh-pro-runtime-collision-test", loaderPath, payloadPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("collision-safe runtime payload overwrote user state: %v\n%s", err, out)
	}
}

func TestRuntimeEmitterLiveTransitionRemovesAOnlyState(t *testing.T) {
	testRuntimeEmitterLiveTransition(t, "activate B")
}

func TestRuntimeEmitterLiveCheckoutTransitionRemovesAOnlyState(t *testing.T) {
	testRuntimeEmitterLiveTransition(t, "checkout B")
}

func testRuntimeEmitterLiveTransition(t *testing.T, switchCommand string) {
	realZsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not installed")
	}
	ctx := context.Background()
	s := newTransitionStore(t, ctx)
	r := NewRuntimeEmitter(s, zsh.Provider{})

	t.Setenv("ZSHPRO_PROFILE", "")
	applyMain := mustEmitTransition(t, r, ctx, "apply", "main")
	t.Setenv("ZSHPRO_PROFILE", "main")
	applyB := mustEmitTransition(t, r, ctx, "apply", "B")

	dir := t.TempDir()
	runtimeRoot := filepath.Join(dir, "runtime")
	if err := os.Mkdir(runtimeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	loader := filepath.Join(dir, "loader.zsh")
	if err := os.WriteFile(loader, []byte((zsh.Provider{}).HookScript()), 0o600); err != nil {
		t.Fatal(err)
	}
	applyMainPath := writeTransitionSource(t, dir, "apply-main.zsh", applyMain)
	applyBPath := writeTransitionSource(t, dir, "apply-b.zsh", applyB)
	shim := filepath.Join(dir, "zsh-pro")
	shimSource := `#!/bin/sh
case "$1:$2:$3" in
  emit:apply:main) printf '%s:%s\n' "$2" "$3" >> "$ZP_EMIT_LOG"; cat "$ZP_APPLY_MAIN" ;;
  emit:apply:B) printf '%s:%s\n' "$2" "$3" >> "$ZP_EMIT_LOG"; cat "$ZP_APPLY_B" ;;
  *) exit 64 ;;
esac
`
	writeEmitterRuntimeShim(t, shim, shimSource)
	validatorLog := filepath.Join(dir, "validator.log")
	validator := filepath.Join(dir, "zsh")
	validatorSource := "#!/bin/sh\nprintf . >> \"$ZP_VALIDATOR_LOG\"\nexec \"$ZP_REAL_ZSH\" \"$@\"\n"
	if err := os.WriteFile(validator, []byte(validatorSource), 0o700); err != nil {
		t.Fatal(err)
	}

	body := `
unset ZSHPRO_PROFILE ZP_ACTIVE_PROFILE
source "$1"
before_path_count=$#path
activate main
[[ "$ZSHPRO_PROFILE" == main ]] || exit 60
[[ "$ZP_ACTIVE_PROFILE" == main ]] || exit 61
[[ "$ZP_A_ONLY" == from-a ]] || exit 61
alias zp_a_only >/dev/null || exit 62
(( ${+functions[zp_a_only_fn]} )) || exit 63
[[ -o extendedglob ]] || exit 64
(( $#path == before_path_count + 1 )) || exit 65

activate main
(( $#path == before_path_count + 1 )) || exit 66
` + switchCommand + `
[[ "$ZSHPRO_PROFILE" == B ]] || exit 66
[[ "$ZP_ACTIVE_PROFILE" == B ]] || exit 67
[[ -z "${ZP_A_ONLY+x}" ]] || exit 67
alias zp_a_only >/dev/null 2>&1 && exit 68
(( ${+functions[zp_a_only_fn]} )) && exit 69
[[ -o extendedglob ]] && exit 70
[[ "$ZP_B_ONLY" == from-b ]] || exit 71
alias zp_b_only >/dev/null || exit 72
(( ${+functions[zp_b_only_fn]} )) || exit 73
(( $#path == before_path_count + 1 )) || exit 74

deactivate
[[ -z "${ZSHPRO_PROFILE+x}" ]] || exit 75
[[ -z "${ZP_ACTIVE_PROFILE+x}" ]] || exit 76
[[ -z "${ZP_A_ONLY+x}" && -z "${ZP_B_ONLY+x}" ]] || exit 76
alias zp_a_only >/dev/null 2>&1 && exit 77
alias zp_b_only >/dev/null 2>&1 && exit 78
(( ${+functions[zp_a_only_fn]} || ${+functions[zp_b_only_fn]} )) && exit 79
[[ -o extendedglob ]] && exit 80
(( $#path == before_path_count )) || exit 81
`
	emitLog := filepath.Join(dir, "emit.log")
	cmd := exec.Command(realZsh, "-f", "-c", body, "zsh-pro-transition-test", loader)
	cmd.Env = transitionEnv(
		"PATH="+dir+":"+os.Getenv("PATH"),
		"ZSHPRO_HOME="+runtimeRoot,
		"ZP_APPLY_MAIN="+applyMainPath,
		"ZP_APPLY_B="+applyBPath,
		"ZP_REAL_ZSH="+realZsh,
		"ZP_VALIDATOR_LOG="+validatorLog,
		"ZP_EMIT_LOG="+emitLog,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("real Store A-to-B transition left residue: %v\n%s", err, out)
	}
	validations, err := os.ReadFile(validatorLog)
	if err != nil {
		t.Fatalf("read validation log: %v", err)
	}
	if string(validations) != ".." {
		t.Fatalf("validation count = %q, want one complete source validation per emitted target payload", validations)
	}
	emissions, err := os.ReadFile(emitLog)
	if err != nil {
		t.Fatalf("read emit log: %v", err)
	}
	if got := string(emissions); got != "apply:main\napply:B\n" {
		t.Fatalf("runtime emitter calls = %q, want one apply per distinct target and no binary deactivate", got)
	}
}

func newTransitionStore(t *testing.T, ctx context.Context) *store.Store {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	s, err := store.New(t.TempDir(), zsh.Provider{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Commit(ctx, "main", transitionProfile(t, transitionProfileA), "transition fixture main"); err != nil {
		t.Fatalf("Commit(main): %v", err)
	}
	if err := s.Create(ctx, "B"); err != nil {
		t.Fatalf("Create(B): %v", err)
	}
	if _, err := s.Commit(ctx, "B", transitionProfile(t, transitionProfileB), "transition fixture B"); err != nil {
		t.Fatalf("Commit(B): %v", err)
	}
	return s
}

func transitionProfile(t *testing.T, source string) model.Profile {
	t.Helper()
	provider := zsh.Provider{}
	blocks, err := provider.Parse([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	return ir.Build(blocks, provider)
}

func assertPairedApplySource(t *testing.T, source string) {
	t.Helper()
	apply := regexp.MustCompile(`__zp_apply_[0-9a-f]{32}\(\) \{`)
	reverse := regexp.MustCompile(`__zp_deactivate_[0-9a-f]{32}\(\) \{`)
	if !apply.MatchString(source) || !reverse.MatchString(source) || !strings.Contains(source, "_zp_run_payload __zp_apply_") {
		t.Fatalf("apply source is not a secure paired runtime payload:\n%s", source)
	}
	for _, generic := range []string{"zp_apply()", "zp_deactivate()", "zp_capture_scalar()", "zp_restore_scalar()"} {
		if strings.Contains(source, generic) {
			t.Fatalf("runtime payload retained generic helper %q:\n%s", generic, source)
		}
	}
}

func mustEmitTransition(t *testing.T, r Emitter, ctx context.Context, mode, name string) string {
	t.Helper()
	source, err := r.Emit(ctx, mode, name)
	if err != nil {
		t.Fatalf("Emit(%q, %q): %v", mode, name, err)
	}
	return source
}

func writeTransitionSource(t *testing.T, dir, name, source string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeEmitterRuntimeShim(t *testing.T, path, source string) {
	t.Helper()
	wrapped := `#!/bin/sh
run_bounded() {
  runtime_timeout="$1"
  shift
  if command -v timeout >/dev/null 2>&1; then
    timeout "$runtime_timeout" "$@"
    return $?
  fi
  "$@" &
  runtime_child=$!
  (
    sleep "$runtime_timeout"
    if kill -0 "$runtime_child" 2>/dev/null; then
      kill -TERM "$runtime_child" 2>/dev/null || :
      exit 124
    fi
  ) &
  runtime_watchdog=$!
  wait "$runtime_child"
  runtime_child_rc=$?
  if kill -0 "$runtime_watchdog" 2>/dev/null; then
    kill -TERM "$runtime_watchdog" 2>/dev/null || :
  fi
  wait "$runtime_watchdog"
  runtime_watchdog_rc=$?
  if [ "$runtime_watchdog_rc" -eq 124 ]; then return 124; fi
  return "$runtime_child_rc"
}
if [ "$1" = runtime ] && [ "$2" = capture ]; then
  timeout="$3"
  shift 4
  run_bounded "$timeout" "$@"
  exit $?
fi
if [ "$1" = runtime ] && [ "$2" = validate ]; then
  timeout="$3"
  run_bounded "$timeout" zsh -n
  exit $?
fi
` + source
	if err := os.WriteFile(path, []byte(wrapped), 0o700); err != nil {
		t.Fatal(err)
	}
}

func transitionEnv(overrides ...string) []string {
	replaced := make(map[string]bool, len(overrides))
	for _, override := range overrides {
		key, _, _ := strings.Cut(override, "=")
		replaced[key] = true
	}
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !replaced[key] {
			env = append(env, entry)
		}
	}
	return append(env, overrides...)
}
