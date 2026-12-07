package mailstore

// Store behavior of providers.go.

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func (f *s1Fixture) mailgunProvider(scope ProviderScope, actor id.ID, name string) id.ID {
	f.t.Helper()
	created, err := f.store.CreateProvider(f.ctx, scope, actor, NewProvider{Kind: ProviderKindMailgun, Name: name,
		Secrets:  &ProviderSecrets{Kind: ProviderKindMailgun, SigningKey: "key-signing-secret"},
		Settings: ProviderSettings{MxHosts: []string{}}}, "request")
	if err != nil {
		f.t.Fatalf("create provider %s: %v", name, err)
	}
	return created.Provider.ID
}

func (f *s1Fixture) bareDomain(workspace id.ID, name string) id.ID {
	f.t.Helper()
	domainID := id.New()
	f.exec("INSERT INTO mail_domains (id, workspace_id, name, status, verify_token, created_at, updated_at) "+
		"VALUES ($1, $2, $3, 'verified', 'token', $4, $4)", domainID, workspace, name, timestamp.Now())
	return domainID
}

func providerIDs(t *testing.T, providers []MailProvider, err error) []id.ID {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	ids := []id.ID{}
	for _, provider := range providers {
		ids = append(ids, provider.ID)
	}
	slices.SortFunc(ids, func(a, b id.ID) int { return strings.Compare(a.String(), b.String()) })
	return ids
}

func TestProvidersOfInstanceAndWorkspacesAreSeparate(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		instance := f.mailgunProvider(ProviderScopeInstance, f.owner, "Shared")
		first := f.mailgunProvider(ProviderScopeWorkspace(f.first), f.owner, "First")
		second := f.mailgunProvider(ProviderScopeWorkspace(f.second), f.other, "Second")
		expected := []id.ID{instance, first}
		slices.SortFunc(expected, func(a, b id.ID) int { return strings.Compare(a.String(), b.String()) })
		usable, err := f.store.ProvidersForWorkspace(f.ctx, f.first, f.owner)
		if got := providerIDs(t, usable, err); !slices.Equal(got, expected) {
			t.Fatalf("providers for the workspace: %v, want %v", got, expected)
		}
		own, err := f.store.ListProviders(f.ctx, ProviderScopeWorkspace(f.first), f.owner)
		if got := providerIDs(t, own, err); !slices.Equal(got, []id.ID{first}) {
			t.Fatalf("workspace providers: %v", got)
		}
		shared, err := f.store.ListProviders(f.ctx, ProviderScopeInstance, f.owner)
		if got := providerIDs(t, shared, err); !slices.Equal(got, []id.ID{instance}) {
			t.Fatalf("instance providers: %v", got)
		}
		// a workspace cannot reach another workspace's provider
		if err := f.store.DeleteProvider(f.ctx, ProviderScopeWorkspace(f.first), f.owner, second,
			"request"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete another workspace's provider: %v", err)
		}
	})
}

func TestWorkspaceProviderNeedsTheSwitch(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		existing := f.mailgunProvider(ProviderScopeWorkspace(f.first), f.owner, "Before")
		f.exec("UPDATE instance_settings SET mail_workspace_providers_enabled = 0 WHERE id = 1")
		_, err := f.store.CreateProvider(f.ctx, ProviderScopeWorkspace(f.first), f.owner,
			NewProvider{Kind: ProviderKindCloudflare, Name: "After"}, "request")
		if !errors.Is(err, Forbidden("workspace_providers_disabled")) {
			t.Fatalf("create with the switch off: %v", err)
		}
		// the instance can still add one, and the existing workspace provider still receives
		f.mailgunProvider(ProviderScopeInstance, f.owner, "Shared")
		if provider, _, err := f.store.LoadProvider(f.ctx, existing); err != nil || provider == nil {
			t.Fatalf("existing provider: %v %v", provider, err)
		}
	})
}

func TestProviderSecretsAreSealedAndNeverListed(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		created, err := f.store.CreateProvider(f.ctx, ProviderScopeInstance, f.owner,
			NewProvider{Kind: ProviderKindPostmark, Name: "Postmark"}, "request")
		if err != nil {
			t.Fatal(err)
		}
		generated := created.Generated
		if generated == nil || generated.Kind != ProviderKindPostmark || len(generated.BasicPassword) < 40 ||
			!strings.HasPrefix(generated.BasicUser, "orbit-") {
			t.Fatalf("postmark credentials were not generated: %+v", generated)
		}
		if !slices.Equal(created.Provider.SecretsSet, []string{"basic_user", "basic_password"}) {
			t.Fatalf("secrets set: %v", created.Provider.SecretsSet)
		}
		if !slices.Equal(created.Provider.Settings.MxHosts, []string{"inbound.postmarkapp.com"}) {
			t.Fatalf("mx hosts: %v", created.Provider.Settings.MxHosts)
		}
		var stored []byte
		f.scalar(&stored, "SELECT secrets FROM mail_providers WHERE id = $1", created.Provider.ID)
		if strings.Contains(string(stored), generated.BasicPassword) || strings.Contains(string(stored),
			generated.BasicUser) {
			t.Fatal("the column holds the secrets in the clear")
		}
		provider, secrets, err := f.store.LoadProvider(f.ctx, created.Provider.ID)
		if err != nil || provider.Kind != ProviderKindPostmark || *secrets != *generated {
			t.Fatalf("load: %+v %+v %v", provider, secrets, err)
		}
		// sealed for this provider only: another provider's bytes do not open
		other := f.mailgunProvider(ProviderScopeInstance, f.owner, "Other")
		f.exec("UPDATE mail_providers SET secrets = $1 WHERE id = $2", stored, other)
		if _, _, err := f.store.LoadProvider(f.ctx, other); !errors.Is(err, ErrCrypto) {
			t.Fatalf("moved secrets opened: %v", err)
		}
	})
}

func TestProviderInUseCannotBeDeleted(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		provider := f.mailgunProvider(ProviderScopeInstance, f.owner, "Shared")
		domain := f.bareDomain(f.first, "example.com")
		if err := f.store.SetDomainRoute(f.ctx, f.first, f.owner, domain, &provider, "request"); err != nil {
			t.Fatal(err)
		}
		listed, err := f.store.ListProviders(f.ctx, ProviderScopeInstance, f.owner)
		if err != nil || listed[0].DomainCount != 1 {
			t.Fatalf("listed: %+v %v", listed, err)
		}
		if err := f.store.DeleteProvider(f.ctx, ProviderScopeInstance, f.owner, provider,
			"request"); !errors.Is(err, Conflict("provider_in_use")) {
			t.Fatalf("delete in use: %v", err)
		}
		if err := f.store.SetDomainRoute(f.ctx, f.first, f.owner, domain, nil, "request"); err != nil {
			t.Fatal(err)
		}
		if err := f.store.DeleteProvider(f.ctx, ProviderScopeInstance, f.owner, provider, "request"); err != nil {
			t.Fatal(err)
		}
		if found, _, err := f.store.LoadProvider(f.ctx, provider); err != nil || found != nil {
			t.Fatalf("deleted provider: %v %v", found, err)
		}
	})
}

func TestDomainCannotUseAnotherWorkspacesProvider(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		foreign := f.mailgunProvider(ProviderScopeWorkspace(f.second), f.other, "Second")
		domain := f.bareDomain(f.first, "example.com")
		if err := f.store.SetDomainRoute(f.ctx, f.first, f.owner, domain, &foreign,
			"request"); !errors.Is(err, Invalid("provider_id")) {
			t.Fatalf("foreign provider: %v", err)
		}
		workspaceID, providerID, found, err := f.store.DomainRoute(f.ctx, "EXAMPLE.com.")
		if err != nil || !found || workspaceID != f.first || providerID != nil {
			t.Fatalf("domain route: %v %v %v %v", workspaceID, providerID, found, err)
		}
	})
}

func TestMemberCannotManageProviders(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		if _, err := f.store.ListProviders(f.ctx, ProviderScopeWorkspace(f.first),
			f.member); !errors.Is(err, Forbidden("mail_forbidden")) {
			t.Fatalf("member: %v", err)
		}
		if _, err := f.store.ProvidersForWorkspace(f.ctx, f.first, f.other); !errors.Is(err, ErrNotFound) {
			t.Fatalf("outsider: %v", err)
		}
	})
}

func TestProviderSettingsAreCleaned(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		region := " EU "
		created, err := f.store.CreateProvider(f.ctx, ProviderScopeInstance, f.owner, NewProvider{
			Kind: ProviderKindMailgun, Name: "  Mailgun ",
			Secrets:  &ProviderSecrets{Kind: ProviderKindMailgun, SigningKey: "k"},
			Settings: ProviderSettings{MxHosts: []string{" MX.Example.COM. ", "", "mx.example.com"}, Region: &region},
		}, "request")
		if err != nil {
			t.Fatal(err)
		}
		provider := created.Provider
		if provider.Name != "Mailgun" || *provider.Settings.Region != "eu" ||
			!slices.Equal(provider.Settings.MxHosts, []string{"mx.example.com"}) {
			t.Fatalf("cleaned: %+v", provider)
		}
		// SES needs a bucket, a region and an SNS topic
		_, err = f.store.CreateProvider(f.ctx, ProviderScopeInstance, f.owner, NewProvider{Kind: ProviderKindSes,
			Name: "SES", Secrets: &ProviderSecrets{Kind: ProviderKindSes, AccessKeyID: "a", SecretAccessKey: "b"}},
			"request")
		if !errors.Is(err, Invalid("bucket")) {
			t.Fatalf("ses without bucket: %v", err)
		}
		// given secrets of another kind, or incomplete ones, are refused
		_, err = f.store.CreateProvider(f.ctx, ProviderScopeInstance, f.owner, NewProvider{Kind: ProviderKindResend,
			Name: "Resend", Secrets: &ProviderSecrets{Kind: ProviderKindResend, APIKey: "k", WebhookSecret: " "}},
			"request")
		if !errors.Is(err, Invalid("secrets")) {
			t.Fatalf("incomplete secrets: %v", err)
		}
		// regenerate is only for the secrets Orbit makes
		_, err = f.store.UpdateProvider(f.ctx, ProviderScopeInstance, f.owner, provider.ID,
			ProviderChange{Regenerate: true}, "request")
		if !errors.Is(err, Invalid("regenerate_secrets")) {
			t.Fatalf("regenerate mailgun: %v", err)
		}
	})
}

func TestRejectedDeliveriesAreKeptForThirtyDays(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newS1Fixture(t, database)
		provider := f.mailgunProvider(ProviderScopeInstance, f.owner, "Shared")
		now := timestamp.Now()
		old := timestamp.Millis(int64(now) - 31*24*60*60*1000)
		from := "someone@sender.example"
		for _, at := range []timestamp.Millis{old, now} {
			if err := f.store.RecordRejected(f.ctx, NewRejection{WorkspaceID: &f.first, ProviderID: provider,
				MailFrom: &from, Recipient: "typo@example.com", Reason: RejectReasonUnknownAddress}, at); err != nil {
				t.Fatal(err)
			}
		}
		if removed, err := f.store.PurgeRejected(f.ctx, now); err != nil || removed != 1 {
			t.Fatalf("purge: %d %v", removed, err)
		}
		var left int64
		f.scalar(&left, "SELECT COUNT(*) FROM mail_rejected_deliveries")
		if left != 1 {
			t.Fatalf("left: %d", left)
		}
	})
}
