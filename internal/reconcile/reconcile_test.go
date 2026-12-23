package reconcile

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/distr-sh/distr-infrastructure-controllers/internal/config"
	"github.com/distr-sh/distr-infrastructure-controllers/internal/status"
	"github.com/distr-sh/distr-infrastructure-controllers/internal/store"
	"github.com/distr-sh/distr-infrastructure-controllers/internal/tofu"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestMain(m *testing.M) {
	if os.Getenv("FAKE_TOFU") != "" {
		os.Exit(fakeTofu(os.Args[1:]))
	}
	os.Exit(m.Run())
}

type fixture struct {
	reconciler *Reconciler
	tracker    *status.Tracker
	store      *store.Store
	logs       *observer.ObservedLogs
	cfg        *config.Config
	runner     *tofu.Runner
}

func newFixture(t *testing.T, cfg config.Config, fakeEnv ...string) *fixture {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	if cfg.InstanceName == "" {
		cfg.InstanceName = "acme-prod"
	}
	if cfg.ApplyMode == "" {
		cfg.ApplyMode = config.ApplyModeAuto
	}
	if cfg.AppVersion == "" {
		cfg.AppVersion = "1.0.0"
	}

	dataStore, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataStore.ModuleDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := &tofu.Runner{
		Binary:           os.Args[0],
		Dir:              dataStore.ModuleDir(),
		Env:              append([]string{"FAKE_TOFU=1"}, fakeEnv...),
		Logger:           logger,
		ProgressInterval: time.Second,
	}
	tracker := &status.Tracker{}
	return &fixture{
		reconciler: New(&cfg, runner, "sha256:aaa", dataStore, tracker, logger, runner.Env),
		tracker:    tracker,
		store:      dataStore,
		logs:       logs,
		cfg:        &cfg,
		runner:     runner,
	}
}

// restart replaces the reconciler like a restart of the controller with an image whose OpenTofu configuration
// has the digest does.
func (f *fixture) restart(moduleDigest string) {
	f.reconciler = New(f.cfg, f.runner, moduleDigest, f.store, f.tracker, f.runner.Logger, f.runner.Env)
}

func (f *fixture) messages() []string {
	entries := f.logs.All()
	m := make([]string, 0, len(entries))
	for _, e := range entries {
		m = append(m, e.Message)
	}
	return m
}

func TestReconcileAppliesChanges(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{}, "FAKE_TOFU_PLAN=changes")

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultSucceeded))
	g.Expect(run.Changes).To(Equal(&status.Changes{Add: 1}))
	g.Expect(f.tracker.Ready()).To(BeTrue())
	g.Expect(f.store.StateExists()).To(BeTrue())
	g.Expect(f.messages()).To(ContainElements(
		"provisioning instance acme-prod for the first time",
		"plan: create random_pet.cluster",
		"apply complete: 1 added, 0 changed, 0 destroyed",
	))

	persisted, err := f.store.ReadPersisted()
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(persisted.LastAppliedVersion).To(Equal("1.0.0"))
	g.Expect(persisted.LastRun.Result).To(Equal(status.ResultSucceeded))

	f.cfg.AppVersion = "1.1.0"
	f.reconciler.Reconcile(context.Background())
	g.Expect(f.messages()).To(ContainElement("upgrading the infrastructure from version 1.0.0 to 1.1.0"))

	f.reconciler.Reconcile(context.Background())
	g.Expect(f.logs.FilterMessageSnippet("drift detected").Len()).To(Equal(1))
}

func TestReconcileNoChanges(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{})

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultSucceeded))
	g.Expect(f.messages()).To(ContainElement("no changes, the infrastructure is up to date"))
}

func TestReconcilePlanModeOnlyShowsThePlan(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{ApplyMode: config.ApplyModePlan}, "FAKE_TOFU_PLAN=changes")

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultPendingChanges))
	g.Expect(f.tracker.Ready()).To(BeTrue())
	g.Expect(f.store.StateExists()).To(BeFalse())
	g.Expect(f.messages()).To(ContainElements(
		"  # random_pet.cluster will be created",
		"changes are pending, set APPLY_MODE=auto to apply them",
	))
}

func TestReconcileFailureMakesUnready(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{}, "FAKE_TOFU_PLAN=changes", "FAKE_TOFU_APPLY_FAIL=1")

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultFailed))
	g.Expect(run.Error).To(ContainSubstring("quota exceeded"))
	g.Expect(f.tracker.Ready()).To(BeFalse())
	g.Expect(f.logs.FilterLevelExact(zapcore.ErrorLevel).FilterMessageSnippet("creating failed").Len()).To(Equal(1))

	persisted, err := f.store.ReadPersisted()
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(persisted.LastAppliedVersion).To(BeEmpty())
}

func TestReconcilePlanErrorIsReported(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{}, "FAKE_TOFU_PLAN=error")

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultFailed))
	g.Expect(run.Error).To(ContainSubstring("No valid credential sources found"))
}

func TestReconcileInitError(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{}, "FAKE_TOFU_INIT_FAIL=1")

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultFailed))
	g.Expect(f.messages()).To(ContainElement("Error: Failed to query available provider packages"))
}

func TestReconcileRequiresLocalBackend(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{}, "FAKE_TOFU_NO_BACKEND=1")

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultFailed))
	g.Expect(run.Error).To(ContainSubstring(`backend "local" {}`))
}

var s3Backend = &config.StateBackend{Bucket: "acme-state", Key: "acme-prod/terraform.tfstate"}

func TestReconcileStoresTheStateInS3(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{StateBackend: s3Backend}, "FAKE_TOFU_PLAN=changes")

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Error).To(BeEmpty())
	g.Expect(run.Result).To(Equal(status.ResultSucceeded))
	g.Expect(filepath.Join(f.store.ModuleDir(), "backend_override.tf")).To(BeAnExistingFile())
	g.Expect(f.store.StateExists()).To(BeFalse())
	// Without a local state the controller cannot tell a first apply from one after the data volume was lost.
	g.Expect(f.logs.FilterMessageSnippet("for the first time").Len()).To(BeZero())
	g.Expect(f.messages()).To(ContainElement(
		"no record of a previous apply in the data volume, planning against the state in S3"))
	persisted, err := f.store.ReadPersisted()
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(persisted.LastAppliedBackend).To(Equal("s3://acme-state/acme-prod/terraform.tfstate"))
}

func TestReconcileLocalBackendRemovesTheOverride(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{})
	override := filepath.Join(f.store.ModuleDir(), "backend_override.tf")
	g.Expect(os.WriteFile(override, []byte(`terraform { backend "s3" {} }`), 0o600)).To(Succeed())

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultSucceeded))
	g.Expect(override).NotTo(BeAnExistingFile())
}

func TestReconcileRefusesToChangeTheBackend(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{StateBackend: s3Backend}, "FAKE_TOFU_PLAN=changes")
	g.Expect(f.reconciler.Reconcile(context.Background()).Result).To(Equal(status.ResultSucceeded))

	f.cfg.StateBackend = nil
	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultFailed))
	g.Expect(run.Error).To(ContainSubstring(
		"the last apply stored the state in s3://acme-state/acme-prod/terraform.tfstate, but it would now be stored " +
			"in the data volume"))

	f.cfg.StateBackend = &config.StateBackend{Bucket: "acme-state", Key: "other/terraform.tfstate"}
	run = f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultFailed))
	g.Expect(run.Error).To(ContainSubstring("would now be stored in s3://acme-state/other/terraform.tfstate"))
}

func TestReconcileRefusesS3AfterALocalApply(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{}, "FAKE_TOFU_PLAN=changes")
	g.Expect(f.reconciler.Reconcile(context.Background()).Result).To(Equal(status.ResultSucceeded))

	f.cfg.StateBackend = s3Backend
	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultFailed))
	g.Expect(run.Error).To(ContainSubstring("the last apply stored the state in the data volume"))
}

func TestReconcileRefusesS3AfterAnApplyOfAnOlderController(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{StateBackend: s3Backend})
	// An older controller recorded no backend, since the state could only be in the data volume.
	g.Expect(f.store.WritePersisted(store.Persisted{LastAppliedVersion: "1.0.0"})).To(Succeed())

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultFailed))
	g.Expect(run.Error).To(ContainSubstring("the last apply stored the state in the data volume"))
}

func TestReconcileRefusesS3WithALocalState(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{StateBackend: s3Backend})
	g.Expect(os.WriteFile(f.store.StatePath(), []byte(`{"version":4}`), 0o600)).To(Succeed())

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultFailed))
	g.Expect(run.Error).To(ContainSubstring("but the data volume holds a state"))
}

func TestReconcileChecksTheS3Backend(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{StateBackend: s3Backend}, "FAKE_TOFU_BACKEND_BUCKET=other-bucket")

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultFailed))
	g.Expect(run.Error).To(ContainSubstring(`the s3 backend has bucket set to "other-bucket" instead of "acme-state"`))
}

func TestReconcileExplainsALockInS3(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{StateBackend: s3Backend}, "FAKE_TOFU_PLAN=locked")

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultFailed))
	g.Expect(f.logs.FilterMessageSnippet(
		"delete s3://acme-state/acme-prod/terraform.tfstate.tflock and the next run continues").Len()).To(Equal(1))

	local := newFixture(t, config.Config{}, "FAKE_TOFU_PLAN=locked")
	local.reconciler.Reconcile(context.Background())
	g.Expect(local.logs.FilterMessageSnippet(".tflock").Len()).To(BeZero())
}

func TestReconcileDestroyNeedsTheInstanceName(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{DestroyConfirm: "yes"}, "FAKE_TOFU_PLAN=changes")

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Operation).To(Equal(status.OperationDestroy))
	g.Expect(run.Result).To(Equal(status.ResultFailed))
	g.Expect(run.Error).To(ContainSubstring(`has to be the instance name "acme-prod"`))
	g.Expect(f.logs.FilterMessageSnippet("planning").Len()).To(BeZero())
}

func TestReconcileDestroy(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{DestroyConfirm: "acme-prod"}, "FAKE_TOFU_PLAN=changes")

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultDestroyed))
	g.Expect(f.messages()).To(ContainElement(
		"all infrastructure is destroyed, the infrastructure application can be undeployed in Distr"))
}

func TestReconcileDestroyIgnoresPlanMode(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{ApplyMode: config.ApplyModePlan, DestroyConfirm: "acme-prod"},
		"FAKE_TOFU_PLAN=changes")

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultDestroyed))
	g.Expect(f.messages()).To(ContainElements(
		"  # random_pet.cluster will be created",
		"all infrastructure is destroyed, the infrastructure application can be undeployed in Distr",
	))
	g.Expect(f.messages()).NotTo(ContainElement("changes are pending, set APPLY_MODE=auto to apply them"))
}

func TestReconcileTellsANewModuleApartFromDrift(t *testing.T) {
	g := NewWithT(t)
	f := newFixture(t, config.Config{}, "FAKE_TOFU_PLAN=changes")

	run := f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultSucceeded))
	g.Expect(run.ModuleDigest).To(Equal("sha256:aaa"))
	g.Expect(filepath.Join(f.store.ModuleDir(), ".terraform", "terraform.tfstate")).To(BeAnExistingFile())

	f.restart("sha256:bbb")
	run = f.reconciler.Reconcile(context.Background())
	g.Expect(run.Result).To(Equal(status.ResultSucceeded))
	g.Expect(run.ModuleDigest).To(Equal("sha256:bbb"))
	g.Expect(f.messages()).To(ContainElement("the OpenTofu configuration in the image changed since the last apply"))
	g.Expect(f.logs.FilterMessageSnippet("drift detected").Len()).To(BeZero())

	persisted, err := f.store.ReadPersisted()
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(persisted.LastAppliedModule).To(Equal("sha256:bbb"))

	f.restart("sha256:bbb")
	f.reconciler.Reconcile(context.Background())
	g.Expect(f.logs.FilterMessageSnippet("drift detected").Len()).To(Equal(1))
}

func TestHashVariablesIgnoresOtherVariablesAndOverriddenValues(t *testing.T) {
	g := NewWithT(t)
	g.Expect(hashVariables([]string{"TF_VAR_a=1", "HOME=/root"})).
		To(Equal(hashVariables([]string{"TF_VAR_a=1"})))
	g.Expect(hashVariables([]string{"TF_VAR_a=0", "TF_VAR_a=1"})).
		To(Equal(hashVariables([]string{"TF_VAR_a=1"})))
	g.Expect(hashVariables([]string{"TF_VAR_a=1"})).
		NotTo(Equal(hashVariables([]string{"TF_VAR_a=2"})))
}
