package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

const testWorkerSource = `import { DurableObject } from "cloudflare:workers";
export class SoloOutsideAlarm extends DurableObject {}
export default { fetch() { return new Response("ok"); } };
`

// cloudflareSetUp is one test's fake Cloudflare, fake mmx, and worker file.
type cloudflareSetUp struct {
	*testWorld
	fake       *fakeCloudflare
	workerFile string
}

func newCloudflareSetUp(t *testing.T) *cloudflareSetUp {
	t.Helper()
	world := newTestWorld(t)
	fake := newFakeCloudflare(t)
	world.environment.cloudflareAPIURL = fake.server.URL
	workerFile := filepath.Join(t.TempDir(), "solo_outside_alarm_worker.js")
	if err := os.WriteFile(workerFile, []byte(testWorkerSource), 0o644); err != nil {
		t.Fatal(err)
	}
	world.secretsToType = []string{fakeCloudflareToken}
	return &cloudflareSetUp{testWorld: world, fake: fake, workerFile: workerFile}
}

func (s *cloudflareSetUp) arguments(extra ...string) []string {
	arguments := []string{"cloudflare", "--repo-dir", s.repositoryDirectory, "--domain", "example.com",
		"--apps", "shop=shop.example.com:acme-shop-uploads,blog=blog.example.com",
		"--backup-bucket", "acme-solo-backups", "--worker-file", s.workerFile}
	return append(arguments, extra...)
}

func (s *cloudflareSetUp) mustRun(extra ...string) {
	s.t.Helper()
	if code := s.run(s.arguments(extra...)...); code != 0 {
		s.t.Fatalf("code %d, stderr:\n%s", code, s.stderr.String())
	}
}

func (s *cloudflareSetUp) vaultChanges() int {
	log := s.mmxArgumentsLog()
	return strings.Count(log, "| secrets set ") + strings.Count(log, "| secrets add-random ")
}

// everySecret lists each value that must never be printed: the API token,
// the tunnel token, each R2 token value, and each value in the vault.
func (s *cloudflareSetUp) everySecret() []string {
	secrets := []string{fakeCloudflareToken, fakeTunnelToken}
	for _, token := range s.fake.tokens {
		secrets = append(secrets, token.Value)
	}
	entries, _ := os.ReadDir(filepath.Join(s.stateDirectory, "vault"))
	for _, entry := range entries {
		value, _ := s.vaultValue(entry.Name())
		secrets = append(secrets, value)
	}
	return secrets
}

func sha256Hex(text string) string {
	digest := sha256.Sum256([]byte(text))
	return hex.EncodeToString(digest[:])
}

func TestCloudflareSetsUpEverythingSoloNeeds(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.mustRun()
	fake := s.fake

	// The summary on stdout is JSON with no secret in it.
	var summary map[string]any
	if err := json.Unmarshal(s.stdout.Bytes(), &summary); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, s.stdout.String())
	}
	subdomain := fake.subdomain
	if !regexp.MustCompile(`^solo-[0-9a-f]{6}$`).MatchString(subdomain) {
		t.Fatalf("workers.dev subdomain %q", subdomain)
	}
	wantSummary := map[string]any{
		"account_id": fakeAccountID, "zone_id": fakeZoneID, "tunnel_id": fakeTunnelID,
		"r2_s3_endpoint": fakeAccountID + ".r2.cloudflarestorage.com",
		"backup_bucket":  "acme-solo-backups", "lock_days": float64(14),
		"worker_url": "https://solo-outside-alarm." + subdomain + ".workers.dev",
		"apps": []any{
			map[string]any{"name": "shop", "host": "shop.example.com", "uploads_bucket": "acme-shop-uploads"},
			map[string]any{"name": "blog", "host": "blog.example.com"},
		},
	}
	if !reflect.DeepEqual(summary, wantSummary) {
		t.Fatalf("summary\n got: %v\nwant: %v", summary, wantSummary)
	}
	s.requireNoSecret(s.everySecret()...)
	if len(s.prompts) != 1 || !strings.Contains(s.prompts[0], "Cloudflare API token") {
		t.Fatalf("prompts: %q", s.prompts)
	}

	// Tunnel and DNS.
	if value, _ := s.vaultValue("cloudflare_tunnel_token"); value != fakeTunnelToken {
		t.Errorf("tunnel token in the vault: %q", value)
	}
	wantTarget := fakeTunnelID + ".cfargotunnel.com"
	wantRecords := []fakeDNSRecord{
		{ID: "dns-1", Type: "CNAME", Name: "shop.example.com", Content: wantTarget, Proxied: true},
		{ID: "dns-2", Type: "CNAME", Name: "blog.example.com", Content: wantTarget, Proxied: true},
	}
	if !reflect.DeepEqual(fake.dnsRecords, wantRecords) {
		t.Errorf("DNS records: %+v", fake.dnsRecords)
	}

	// Cache Rule.
	if len(fake.cacheRules) != 1 {
		t.Fatalf("cache rules: %v", fake.cacheRules)
	}
	rule := fake.cacheRules[0]
	parameters, _ := rule["action_parameters"].(map[string]any)
	edgeTTL, _ := parameters["edge_ttl"].(map[string]any)
	if rule["action"] != "set_cache_settings" || rule["ref"] != cacheRuleReference || parameters["cache"] != true || edgeTTL["mode"] != "bypass_by_default" {
		t.Errorf("cache rule: %v", rule)
	}
	if expression, _ := rule["expression"].(string); expression != `(http.host in {"shop.example.com" "blog.example.com"})` {
		t.Errorf("cache rule expression: %s", expression)
	}

	// Buckets and the Bucket Lock on the backup bucket only (two prefix rules
	// locking WAL archives and backup folders while leaving pgBackRest's
	// mutable backup.info / archive.info index files writable).
	if !fake.buckets["acme-solo-backups"] || !fake.buckets["acme-shop-uploads"] || len(fake.buckets) != 2 {
		t.Errorf("buckets: %v", fake.buckets)
	}
	if len(fake.locks) != 1 {
		t.Fatalf("locks: %v", fake.locks)
	}
	var lock struct {
		Rules []struct {
			ID        string `json:"id"`
			Enabled   bool   `json:"enabled"`
			Prefix    string `json:"prefix"`
			Condition struct {
				Type          string `json:"type"`
				MaxAgeSeconds int    `json:"maxAgeSeconds"`
			} `json:"condition"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(fake.locks["acme-solo-backups"], &lock); err != nil || len(lock.Rules) != 2 {
		t.Fatalf("backup bucket lock: %s", fake.locks["acme-solo-backups"])
	}
	wantPrefixes := map[string]string{
		bucketLockWALRuleID:  bucketLockWALPrefix,
		bucketLockDataRuleID: bucketLockDataPrefix,
	}
	for _, got := range lock.Rules {
		if !got.Enabled || got.Prefix != wantPrefixes[got.ID] || got.Condition.Type != "Age" || got.Condition.MaxAgeSeconds != 14*86400 {
			t.Errorf("lock rule: %+v", got)
		}
		delete(wantPrefixes, got.ID)
	}
	if len(wantPrefixes) != 0 {
		t.Errorf("missing lock rules: %v", wantPrefixes)
	}

	// Scoped R2 tokens: one per bucket, each reaching only its own bucket,
	// and the S3 key pair in the vault derived from the token's value.
	if len(fake.tokens) != 2 {
		t.Fatalf("tokens: %+v", fake.tokens)
	}
	for _, check := range []struct{ tokenName, bucket, idKey, secretKey string }{
		{"solo-r2-backup", "acme-solo-backups", "pgbackrest_r2_access_key_id", "pgbackrest_r2_secret_access_key"},
		{"solo-r2-shop-uploads", "acme-shop-uploads", "shop_R2_ACCESS_KEY_ID", "shop_R2_SECRET_ACCESS_KEY"},
	} {
		token, found := fake.tokenNamed(check.tokenName)
		if !found {
			t.Errorf("no token named %s", check.tokenName)
			continue
		}
		var policies []struct {
			Effect           string            `json:"effect"`
			Resources        map[string]string `json:"resources"`
			PermissionGroups []map[string]string
		}
		if err := json.Unmarshal(token.Policies, &policies); err != nil || len(policies) != 1 {
			t.Errorf("%s policies: %s", check.tokenName, token.Policies)
			continue
		}
		wantResources := map[string]string{"com.cloudflare.edge.r2.bucket." + fakeAccountID + "_default_" + check.bucket: "*"}
		if policies[0].Effect != "allow" || !reflect.DeepEqual(policies[0].Resources, wantResources) {
			t.Errorf("%s resources: %+v", check.tokenName, policies[0])
		}
		var raw []struct {
			PermissionGroups []map[string]string `json:"permission_groups"`
		}
		_ = json.Unmarshal(token.Policies, &raw)
		if len(raw[0].PermissionGroups) != 1 || raw[0].PermissionGroups[0]["id"] != fakeGroupID {
			t.Errorf("%s permission groups: %+v", check.tokenName, raw[0].PermissionGroups)
		}
		if value, _ := s.vaultValue(check.idKey); value != token.ID {
			t.Errorf("%s is %q, want the token's ID %q", check.idKey, value, token.ID)
		}
		if value, _ := s.vaultValue(check.secretKey); value != sha256Hex(token.Value) {
			t.Errorf("%s is %q, want the SHA-256 of the token's value", check.secretKey, value)
		}
	}
	if _, found := s.vaultValue("blog_R2_ACCESS_KEY_ID"); found {
		t.Error("an app without an uploads bucket got R2 keys")
	}

	// The Worker.
	worker := fake.workers["solo-outside-alarm"]
	if worker == nil {
		t.Fatal("the Worker was not uploaded")
	}
	if worker.Module != testWorkerSource {
		t.Errorf("uploaded module: %q", worker.Module)
	}
	wantBindings := []any{map[string]any{"type": "durable_object_namespace", "name": "SOLO_OUTSIDE_ALARM", "class_name": "SoloOutsideAlarm"}}
	if !reflect.DeepEqual(worker.Metadata["bindings"], wantBindings) || worker.Metadata["main_module"] != "solo_outside_alarm_worker.js" {
		t.Errorf("worker metadata: %v", worker.Metadata)
	}
	wantMigrations := map[string]any{"new_tag": "v1", "new_sqlite_classes": []any{"SoloOutsideAlarm"}}
	if !reflect.DeepEqual(worker.Metadata["migrations"], wantMigrations) || worker.MigrationTag != "v1" {
		t.Errorf("worker migrations: %v", worker.Metadata["migrations"])
	}
	if !reflect.DeepEqual(worker.Schedules, []map[string]string{{"cron": "*/5 * * * *"}}) {
		t.Errorf("schedules: %v", worker.Schedules)
	}
	if worker.WorkersDev["enabled"] != true || worker.WorkersDev["previews_enabled"] != false {
		t.Errorf("workers.dev: %v", worker.WorkersDev)
	}
	alarmToken, _ := s.vaultValue("outside_alarm_check_in_token")
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(alarmToken) || worker.Secrets["SOLO_OUTSIDE_ALARM_TOKEN"] != alarmToken {
		t.Errorf("the vault's check-in token %q and the Worker's %q differ or are malformed", alarmToken, worker.Secrets["SOLO_OUTSIDE_ALARM_TOKEN"])
	}
	s.requireNoSecret(alarmToken)
}

func TestCloudflareRerunChangesNothingExceptTheWorkerUpload(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.mustRun()
	alarmToken, _ := s.vaultValue("outside_alarm_check_in_token")
	changesBefore := s.vaultChanges()
	tokensBefore := append([]fakeToken(nil), s.fake.tokens...)

	s.fake.resetRequests()
	s.secretsToType = []string{fakeCloudflareToken}
	s.mustRun()

	wantWrites := []string{
		"PUT /accounts/" + fakeAccountID + "/workers/scripts/solo-outside-alarm",
		"POST /accounts/" + fakeAccountID + "/workers/scripts/solo-outside-alarm/subdomain",
		"PUT /accounts/" + fakeAccountID + "/workers/scripts/solo-outside-alarm/schedules",
	}
	if writes := s.fake.writes(); !reflect.DeepEqual(writes, wantWrites) {
		t.Errorf("a rerun wrote\n%v\nwant\n%v", writes, wantWrites)
	}
	if s.vaultChanges() != changesBefore {
		t.Errorf("a rerun changed the vault:\n%s", s.mmxArgumentsLog())
	}
	if !reflect.DeepEqual(s.fake.tokens, tokensBefore) {
		t.Error("a rerun replaced an R2 token")
	}
	worker := s.fake.workers["solo-outside-alarm"]
	if worker.Uploads != 2 || worker.Metadata["migrations"] != nil {
		t.Errorf("second upload: uploads %d, migrations %v", worker.Uploads, worker.Metadata["migrations"])
	}
	if !reflect.DeepEqual(worker.Metadata["keep_bindings"], []any{"secret_text"}) {
		t.Errorf("keep_bindings: %v", worker.Metadata["keep_bindings"])
	}
	if value, _ := s.vaultValue("outside_alarm_check_in_token"); value != alarmToken || worker.Secrets["SOLO_OUTSIDE_ALARM_TOKEN"] != alarmToken {
		t.Error("a rerun changed the check-in token")
	}
	if s.fake.subdomainPuts != 1 || len(s.fake.dnsRecords) != 2 || len(s.fake.cacheRules) != 1 {
		t.Errorf("subdomain puts %d, DNS records %d, cache rules %d", s.fake.subdomainPuts, len(s.fake.dnsRecords), len(s.fake.cacheRules))
	}
	s.requireNoSecret(s.everySecret()...)
}

func TestCloudflareReplacesAnR2TokenWhoseKeysTheVaultLost(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.mustRun()
	oldToken, _ := s.fake.tokenNamed("solo-r2-backup")
	if err := os.Remove(filepath.Join(s.stateDirectory, "vault", "pgbackrest_r2_secret_access_key")); err != nil {
		t.Fatal(err)
	}

	s.secretsToType = []string{fakeCloudflareToken}
	s.mustRun()
	newToken, found := s.fake.tokenNamed("solo-r2-backup")
	if !found || newToken.ID == oldToken.ID {
		t.Fatalf("the token was not replaced: %+v", newToken)
	}
	if len(s.fake.tokens) != 2 {
		t.Errorf("tokens: %+v", s.fake.tokens)
	}
	if value, _ := s.vaultValue("pgbackrest_r2_access_key_id"); value != newToken.ID {
		t.Errorf("access key ID %q, want %q", value, newToken.ID)
	}
	if value, _ := s.vaultValue("pgbackrest_r2_secret_access_key"); value != sha256Hex(newToken.Value) {
		t.Errorf("secret access key %q", value)
	}
	s.requireNoSecret(s.everySecret()...)
}

func TestCloudflareReplacesAWorkerSecretTheVaultLost(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.mustRun()
	oldToken, _ := s.vaultValue("outside_alarm_check_in_token")
	os.Remove(filepath.Join(s.stateDirectory, "vault", "outside_alarm_check_in_token"))

	s.secretsToType = []string{fakeCloudflareToken}
	s.mustRun()
	newToken, _ := s.vaultValue("outside_alarm_check_in_token")
	if newToken == "" || newToken == oldToken || s.fake.workers["solo-outside-alarm"].Secrets["SOLO_OUTSIDE_ALARM_TOKEN"] != newToken {
		t.Errorf("old token %q, new token %q, Worker's %q", oldToken, newToken, s.fake.workers["solo-outside-alarm"].Secrets["SOLO_OUTSIDE_ALARM_TOKEN"])
	}
}

func TestCloudflareFixesWhatItFindsAndKeepsThePersonsOwnRules(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.fake.tunnelExists = true
	s.fake.buckets["acme-solo-backups"] = true
	s.fake.locks["acme-solo-backups"] = json.RawMessage(`{"rules":[{"id":"solo-backup-lock","enabled":true,"prefix":"","condition":{"type":"Age","maxAgeSeconds":86400}}]}`)
	s.fake.dnsRecords = []fakeDNSRecord{{ID: "solo-1", Type: "CNAME", Name: "shop.example.com", Content: fakeTunnelID + ".cfargotunnel.com.", Proxied: false}}
	s.fake.cacheRules = []map[string]any{
		{"id": "mine", "ref": "mine", "expression": `(http.host eq "docs.example.com")`, "action": "set_cache_settings", "enabled": true,
			"action_parameters": map[string]any{"cache": true}, "version": "1", "last_updated": "2026-01-01T00:00:00Z"},
		{"id": "old", "ref": cacheRuleReference, "expression": `(http.host in {"shop.example.com"})`, "action": "set_cache_settings", "enabled": true,
			"action_parameters": map[string]any{"cache": false}},
	}
	s.mustRun("--lock-days", "30")

	if len(s.choicePrompts) != 0 {
		t.Errorf("an existing Solo tunnel CNAME should auto-proxy without prompting: %q", s.choicePrompts)
	}
	if len(s.fake.dnsRecords) != 2 || s.fake.dnsRecords[0].ID != "solo-1" || s.fake.dnsRecords[0].Content != fakeTunnelID+".cfargotunnel.com" || !s.fake.dnsRecords[0].Proxied {
		t.Errorf("DNS records: %+v", s.fake.dnsRecords)
	}
	var summary map[string]any
	if err := json.Unmarshal(s.stdout.Bytes(), &summary); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if _, hasPending := summary["pending_dns_hosts"]; hasPending {
		t.Errorf("expected no pending_dns_hosts, got %v", summary["pending_dns_hosts"])
	}
	if len(s.fake.cacheRules) != 2 || s.fake.cacheRules[0]["ref"] != "mine" || s.fake.cacheRules[1]["ref"] != cacheRuleReference {
		t.Fatalf("cache rules: %v", s.fake.cacheRules)
	}
	if expression, _ := s.fake.cacheRules[1]["expression"].(string); !strings.Contains(expression, "blog.example.com") {
		t.Errorf("our cache rule was not updated: %v", s.fake.cacheRules[1])
	}
	if !strings.Contains(string(s.fake.locks["acme-solo-backups"]), "2592000") {
		t.Errorf("lock: %s", s.fake.locks["acme-solo-backups"])
	}
	if s.fake.count("POST /accounts/"+fakeAccountID+"/cfd_tunnel") != 0 {
		t.Error("an existing tunnel was created again")
	}
	if value, _ := s.vaultValue("cloudflare_tunnel_token"); value != fakeTunnelToken {
		t.Errorf("tunnel token in the vault: %q", value)
	}
}

func TestCloudflareKeepsExistingCNAMEPointingElsewhereByDefault(t *testing.T) {
	for _, nonInteractive := range []bool{false, true} {
		name := "interactive_enter"
		if nonInteractive {
			name = "non_interactive"
		}
		t.Run(name, func(t *testing.T) {
			s := newCloudflareSetUp(t)
			s.nonInteractiveChoice = nonInteractive
			s.choicesToType = []string{""}
			s.fake.dnsRecords = []fakeDNSRecord{
				{ID: "ext-1", Type: "CNAME", Name: "shop.example.com", Content: "shop.onrender.com", Proxied: false},
			}
			s.mustRun()

			if !strings.Contains(s.stderr.String(), "shop.example.com currently points to CNAME shop.onrender.com (DNS only)") {
				t.Errorf("stderr did not show existing record:\n%s", s.stderr.String())
			}
			if nonInteractive && len(s.choicePrompts) != 0 {
				t.Errorf("non-interactive run prompted: %q", s.choicePrompts)
			}
			if !nonInteractive && len(s.choicePrompts) != 1 {
				t.Errorf("expected 1 choice prompt, got %q", s.choicePrompts)
			}
			// Existing CNAME for shop stays untouched; blog gets its tunnel CNAME.
			wantTarget := fakeTunnelID + ".cfargotunnel.com"
			wantRecords := []fakeDNSRecord{
				{ID: "ext-1", Type: "CNAME", Name: "shop.example.com", Content: "shop.onrender.com", Proxied: false},
				{ID: "dns-1", Type: "CNAME", Name: "blog.example.com", Content: wantTarget, Proxied: true},
			}
			if !reflect.DeepEqual(s.fake.dnsRecords, wantRecords) {
				t.Errorf("DNS records:\n got: %+v\nwant: %+v", s.fake.dnsRecords, wantRecords)
			}
			// Cache rule covers only blog.example.com, never the kept host shop.example.com.
			if len(s.fake.cacheRules) != 1 {
				t.Fatalf("cache rules: %v", s.fake.cacheRules)
			}
			if expr, _ := s.fake.cacheRules[0]["expression"].(string); expr != `(http.host in {"blog.example.com"})` {
				t.Errorf("cache rule expression touched kept host: %s", expr)
			}
			// Rest of Cloudflare setup still completes cleanly.
			if !s.fake.tunnelExists || len(s.fake.locks) != 1 || s.fake.workers["solo-outside-alarm"] == nil {
				t.Errorf("expected tunnel, bucket lock, and Worker to finish cleanly")
			}
			var summary cloudflareSummary
			if err := json.Unmarshal(s.stdout.Bytes(), &summary); err != nil {
				t.Fatalf("stdout is not JSON: %v", err)
			}
			wantPending := []pendingDNSHost{{
				Host:            "shop.example.com",
				ExistingRecords: []pendingDNSRecord{{Type: "CNAME", Content: "shop.onrender.com", Proxied: false}},
			}}
			if !reflect.DeepEqual(summary.PendingDNSHosts, wantPending) {
				t.Errorf("pending_dns_hosts:\n got: %+v\nwant: %+v", summary.PendingDNSHosts, wantPending)
			}
		})
	}
}

func TestCloudflareReplacesExistingCNAMEWithPromptOrFlag(t *testing.T) {
	for _, viaFlag := range []bool{false, true} {
		name := "interactive_replace"
		if viaFlag {
			name = "flag_replace_existing_dns"
		}
		t.Run(name, func(t *testing.T) {
			s := newCloudflareSetUp(t)
			s.fake.dnsRecords = []fakeDNSRecord{
				{ID: "ext-1", Type: "CNAME", Name: "shop.example.com", Content: "shop.onrender.com", Proxied: false},
			}
			if viaFlag {
				s.mustRun("--replace-existing-dns")
				if !strings.Contains(s.stderr.String(), "CNAME shop.onrender.com (DNS only)") {
					t.Errorf("--replace-existing-dns did not log the replaced record before replacing:\n%s", s.stderr.String())
				}
			} else {
				s.choicesToType = []string{"replace"}
				s.mustRun()
			}
			if viaFlag && len(s.choicePrompts) != 0 {
				t.Errorf("--replace-existing-dns should not prompt, got %q", s.choicePrompts)
			}
			if !viaFlag && len(s.choicePrompts) != 1 {
				t.Errorf("expected 1 choice prompt, got %q", s.choicePrompts)
			}
			wantTarget := fakeTunnelID + ".cfargotunnel.com"
			wantRecords := []fakeDNSRecord{
				{ID: "ext-1", Type: "CNAME", Name: "shop.example.com", Content: wantTarget, Proxied: true},
				{ID: "dns-1", Type: "CNAME", Name: "blog.example.com", Content: wantTarget, Proxied: true},
			}
			if !reflect.DeepEqual(s.fake.dnsRecords, wantRecords) {
				t.Errorf("DNS records:\n got: %+v\nwant: %+v", s.fake.dnsRecords, wantRecords)
			}
			var summary map[string]any
			if err := json.Unmarshal(s.stdout.Bytes(), &summary); err != nil {
				t.Fatalf("stdout is not JSON: %v", err)
			}
			if _, hasPending := summary["pending_dns_hosts"]; hasPending {
				t.Errorf("expected no pending_dns_hosts after replace, got %v", summary["pending_dns_hosts"])
			}
		})
	}
}

func TestCloudflareKeepsExistingAAndAAAAByDefault(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.choicesToType = []string{"keep"}
	s.fake.dnsRecords = []fakeDNSRecord{
		{ID: "a-1", Type: "A", Name: "shop.example.com", Content: "203.0.113.7", Proxied: true},
		{ID: "aaaa-1", Type: "AAAA", Name: "shop.example.com", Content: "2001:db8::7", Proxied: true},
		{ID: "mx-1", Type: "MX", Name: "shop.example.com", Content: "mx.fastmail.com", Proxied: false},
	}
	s.mustRun()

	if !strings.Contains(s.stderr.String(), "A 203.0.113.7") || !strings.Contains(s.stderr.String(), "AAAA 2001:db8::7") {
		t.Errorf("stderr did not list existing A and AAAA records:\n%s", s.stderr.String())
	}
	if len(s.fake.dnsRecords) != 4 || s.fake.dnsRecords[0].ID != "a-1" || s.fake.dnsRecords[1].ID != "aaaa-1" || s.fake.dnsRecords[2].ID != "mx-1" {
		t.Errorf("existing records should stay untouched: %+v", s.fake.dnsRecords)
	}
	var summary cloudflareSummary
	if err := json.Unmarshal(s.stdout.Bytes(), &summary); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	wantPending := []pendingDNSHost{{
		Host: "shop.example.com",
		ExistingRecords: []pendingDNSRecord{
			{Type: "A", Content: "203.0.113.7", Proxied: true},
			{Type: "AAAA", Content: "2001:db8::7", Proxied: true},
		},
	}}
	if !reflect.DeepEqual(summary.PendingDNSHosts, wantPending) {
		t.Errorf("pending_dns_hosts:\n got: %+v\nwant: %+v", summary.PendingDNSHosts, wantPending)
	}
}

func TestCloudflareReplacesMultipleConflictingAddressRecordsCleanly(t *testing.T) {
	for _, viaFlag := range []bool{false, true} {
		name := "interactive_replace"
		if viaFlag {
			name = "flag_replace_existing_dns"
		}
		t.Run(name, func(t *testing.T) {
			s := newCloudflareSetUp(t)
			s.fake.dnsRecords = []fakeDNSRecord{
				{ID: "a-1", Type: "A", Name: "shop.example.com", Content: "203.0.113.7", Proxied: true},
				{ID: "a-2", Type: "A", Name: "shop.example.com", Content: "203.0.113.8", Proxied: false},
				{ID: "aaaa-1", Type: "AAAA", Name: "shop.example.com", Content: "2001:db8::7", Proxied: true},
				{ID: "https-1", Type: "HTTPS", Name: "shop.example.com", Content: "1 . alpn=h2", Proxied: false},
				{ID: "svcb-1", Type: "SVCB", Name: "shop.example.com", Content: "1 target.example.net.", Proxied: false},
				{ID: "mx-1", Type: "MX", Name: "shop.example.com", Content: "mx.fastmail.com", Proxied: false},
				{ID: "txt-1", Type: "TXT", Name: "shop.example.com", Content: "v=spf1 ~all", Proxied: false},
			}
			if viaFlag {
				s.mustRun("--replace-existing-dns")
				for _, want := range []string{"A 203.0.113.7 (proxied)", "A 203.0.113.8 (DNS only)", "AAAA 2001:db8::7 (proxied)", "HTTPS 1 . alpn=h2 (DNS only)", "SVCB 1 target.example.net. (DNS only)"} {
					if !strings.Contains(s.stderr.String(), want) {
						t.Errorf("--replace-existing-dns did not log %q before replacing:\n%s", want, s.stderr.String())
					}
				}
			} else {
				s.choicesToType = []string{"replace"}
				s.mustRun()
			}
			if s.fake.count("POST /zones/"+fakeZoneID+"/dns_records/batch") != 1 {
				t.Errorf("expected 1 atomic batch DNS replacement, got %d (writes: %v)", s.fake.count("POST /zones/"+fakeZoneID+"/dns_records/batch"), s.fake.writes())
			}
			if s.fake.count("DELETE /zones/"+fakeZoneID+"/dns_records/") != 0 {
				t.Errorf("expected no non-atomic per-record DELETEs, got writes: %v", s.fake.writes())
			}

			wantTarget := fakeTunnelID + ".cfargotunnel.com"
			var shopCNAMEs, blogCNAMEs, otherShopAddress int
			var foundMX, foundTXT bool
			for _, record := range s.fake.dnsRecords {
				switch {
				case record.ID == "mx-1":
					foundMX = true
				case record.ID == "txt-1":
					foundTXT = true
				case record.Name == "shop.example.com" && record.Type == "CNAME" && record.Content == wantTarget && record.Proxied:
					shopCNAMEs++
				case record.Name == "blog.example.com" && record.Type == "CNAME" && record.Content == wantTarget && record.Proxied:
					blogCNAMEs++
				case record.Name == "shop.example.com":
					otherShopAddress++
				}
			}
			if shopCNAMEs != 1 || blogCNAMEs != 1 || otherShopAddress != 0 || !foundMX || !foundTXT {
				t.Fatalf("unexpected DNS records after replace: %+v", s.fake.dnsRecords)
			}
		})
	}
}

func TestCloudflareCutoverRerunWithReplaceExistingDNSFinishesPendingHost(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.choicesToType = []string{""}
	s.fake.dnsRecords = []fakeDNSRecord{
		{ID: "a-1", Type: "A", Name: "shop.example.com", Content: "203.0.113.7", Proxied: false},
	}
	// First run keeps shop.example.com untouched.
	s.mustRun()
	if s.fake.dnsRecords[0].Type != "A" {
		t.Fatalf("first run replaced A record: %+v", s.fake.dnsRecords)
	}

	// Chapter 4 cutover rerun switches shop.example.com via --replace-existing-dns without prompting.
	s.secretsToType = []string{fakeCloudflareToken}
	s.choicePrompts = nil
	s.mustRun("--replace-existing-dns")
	if len(s.choicePrompts) != 0 {
		t.Errorf("cutover rerun prompted: %q", s.choicePrompts)
	}
	wantTarget := fakeTunnelID + ".cfargotunnel.com"
	for _, record := range s.fake.dnsRecords {
		if record.Type != "CNAME" || record.Content != wantTarget || !record.Proxied {
			t.Errorf("unexpected DNS record after cutover: %+v", record)
		}
	}
	if len(s.fake.cacheRules) != 1 {
		t.Fatalf("cache rules after cutover: %v", s.fake.cacheRules)
	}
	if expr, _ := s.fake.cacheRules[0]["expression"].(string); expr != `(http.host in {"shop.example.com" "blog.example.com"})` {
		t.Errorf("cache rule after cutover did not add switched host: %s", expr)
	}
	var summary map[string]any
	if err := json.Unmarshal(s.stdout.Bytes(), &summary); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if _, hasPending := summary["pending_dns_hosts"]; hasPending {
		t.Errorf("cutover summary still lists pending_dns_hosts: %v", summary["pending_dns_hosts"])
	}
}

func TestCloudflareSkipsCacheRuleWhenEveryHostKeepsExistingDNS(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.choicesToType = []string{"", ""}
	s.fake.dnsRecords = []fakeDNSRecord{
		{ID: "a-1", Type: "A", Name: "shop.example.com", Content: "203.0.113.7", Proxied: true},
		{ID: "a-2", Type: "A", Name: "blog.example.com", Content: "203.0.113.8", Proxied: true},
	}
	s.mustRun()
	if s.fake.count("PUT /zones/"+fakeZoneID+"/rulesets/") != 0 || s.fake.cacheRules != nil {
		t.Errorf("expected no cache rule write when every host kept existing DNS, got writes: %v", s.fake.writes())
	}
	if !strings.Contains(s.stderr.String(), "Cache rule: skipped") {
		t.Errorf("stderr did not mention skipped cache rule:\n%s", s.stderr.String())
	}
}

func TestCloudflarePaginatesDNSRecordsBeyondFirstPage(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.choicesToType = []string{""}
	for i := 0; i < 105; i++ {
		s.fake.dnsRecords = append(s.fake.dnsRecords, fakeDNSRecord{
			ID: fmt.Sprintf("txt-%d", i), Type: "TXT", Name: "shop.example.com", Content: fmt.Sprintf("v=test-%d", i),
		})
	}
	s.fake.dnsRecords = append(s.fake.dnsRecords, fakeDNSRecord{
		ID: "a-page-2", Type: "A", Name: "shop.example.com", Content: "203.0.113.99", Proxied: true,
	})
	s.mustRun()

	var summary cloudflareSummary
	if err := json.Unmarshal(s.stdout.Bytes(), &summary); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	wantPending := []pendingDNSHost{{
		Host:            "shop.example.com",
		ExistingRecords: []pendingDNSRecord{{Type: "A", Content: "203.0.113.99", Proxied: true}},
	}}
	if !reflect.DeepEqual(summary.PendingDNSHosts, wantPending) {
		t.Errorf("expected A record from page 2 in pending_dns_hosts, got %+v", summary.PendingDNSHosts)
	}
}

func TestCloudflareDetectsCoveringWildcardAndKeepsWildcardOnReplace(t *testing.T) {
	// Default Enter keeps wildcard routing without creating an exact CNAME or cache rule entry.
	s := newCloudflareSetUp(t)
	s.choicesToType = []string{""}
	s.fake.dnsRecords = []fakeDNSRecord{
		{ID: "wc-1", Type: "A", Name: "*.example.com", Content: "203.0.113.50", Proxied: true},
	}
	if code := s.run("cloudflare", "--repo-dir", s.repositoryDirectory, "--domain", "example.com",
		"--apps", "shop=shop.example.com", "--backup-bucket", "acme-solo-backups", "--worker-file", s.workerFile); code != 0 {
		t.Fatalf("code %d, stderr:\n%s", code, s.stderr.String())
	}
	if !strings.Contains(s.stderr.String(), "covered by wildcard DNS at *.example.com") {
		t.Errorf("stderr did not report covering wildcard:\n%s", s.stderr.String())
	}
	if !strings.Contains(s.stderr.String(), "also overrides *.example.com for any subdomains beneath shop.example.com") {
		t.Errorf("stderr did not warn about subdomains beneath the exact record:\n%s", s.stderr.String())
	}
	if len(s.fake.dnsRecords) != 1 || s.fake.dnsRecords[0].ID != "wc-1" {
		t.Errorf("expected wildcard untouched and no exact CNAME created: %+v", s.fake.dnsRecords)
	}
	if s.fake.cacheRules != nil {
		t.Errorf("expected no cache rule for kept wildcard-covered host, got %v", s.fake.cacheRules)
	}
	var summary cloudflareSummary
	if err := json.Unmarshal(s.stdout.Bytes(), &summary); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	wantPending := []pendingDNSHost{{
		Host:            "shop.example.com",
		ExistingRecords: []pendingDNSRecord{{Name: "*.example.com", Type: "A", Content: "203.0.113.50", Proxied: true}},
	}}
	if !reflect.DeepEqual(summary.PendingDNSHosts, wantPending) {
		t.Errorf("pending_dns_hosts:\n got: %+v\nwant: %+v", summary.PendingDNSHosts, wantPending)
	}

	// Cutover with --replace-existing-dns creates ONLY the exact CNAME and leaves *.example.com intact.
	s.secretsToType = []string{fakeCloudflareToken}
	if code := s.run("cloudflare", "--repo-dir", s.repositoryDirectory, "--domain", "example.com",
		"--apps", "shop=shop.example.com", "--backup-bucket", "acme-solo-backups", "--worker-file", s.workerFile,
		"--replace-existing-dns"); code != 0 {
		t.Fatalf("code %d, stderr:\n%s", code, s.stderr.String())
	}
	if !strings.Contains(s.stderr.String(), "previously covered by wildcard *.example.com") || !strings.Contains(s.stderr.String(), "A 203.0.113.50 (proxied)") {
		t.Errorf("stderr did not log shadowed wildcard record:\n%s", s.stderr.String())
	}
	wantTarget := fakeTunnelID + ".cfargotunnel.com"
	var foundWildcard, foundExact bool
	for _, record := range s.fake.dnsRecords {
		if record.ID == "wc-1" && record.Name == "*.example.com" && record.Type == "A" {
			foundWildcard = true
		}
		if record.Name == "shop.example.com" && record.Type == "CNAME" && record.Content == wantTarget && record.Proxied {
			foundExact = true
		}
	}
	if !foundWildcard || !foundExact || len(s.fake.dnsRecords) != 2 {
		t.Fatalf("expected intact wildcard plus exact tunnel CNAME, got %+v", s.fake.dnsRecords)
	}
	if len(s.fake.cacheRules) != 1 || s.fake.cacheRules[0]["expression"] != `(http.host in {"shop.example.com"})` {
		t.Errorf("expected cache rule for shop.example.com after cutover, got %v", s.fake.cacheRules)
	}
}

func TestCloudflareBatchReplacesCNAMEPlusHTTPSAtomically(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.fake.dnsRecords = []fakeDNSRecord{
		{ID: "cname-1", Type: "CNAME", Name: "shop.example.com", Content: "shop.onrender.com", Proxied: false},
		{ID: "https-1", Type: "HTTPS", Name: "shop.example.com", Content: "1 . alpn=h2", Proxied: false},
	}
	s.mustRun("--replace-existing-dns")
	if s.fake.count("POST /zones/"+fakeZoneID+"/dns_records/batch") != 1 {
		t.Errorf("expected 1 atomic batch request for CNAME+HTTPS, got writes: %v", s.fake.writes())
	}
	wantTarget := fakeTunnelID + ".cfargotunnel.com"
	wantRecords := []fakeDNSRecord{
		{ID: "cname-1", Type: "CNAME", Name: "shop.example.com", Content: wantTarget, Proxied: true},
		{ID: "dns-1", Type: "CNAME", Name: "blog.example.com", Content: wantTarget, Proxied: true},
	}
	if !reflect.DeepEqual(s.fake.dnsRecords, wantRecords) {
		t.Errorf("DNS records:\n got: %+v\nwant: %+v", s.fake.dnsRecords, wantRecords)
	}
}

func TestCloudflareAllowsCNAMEAtApexWithMXAndTXTRecords(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.fake.dnsRecords = []fakeDNSRecord{
		{ID: "mx-1", Type: "MX", Name: "example.com", Content: "mx.fastmail.com", Proxied: false},
		{ID: "txt-1", Type: "TXT", Name: "example.com", Content: "v=spf1 include:spf.messagingengine.com ~all", Proxied: false},
	}
	if code := s.run("cloudflare", "--repo-dir", s.repositoryDirectory, "--domain", "example.com",
		"--apps", "shop=example.com", "--backup-bucket", "acme-solo-backups", "--worker-file", s.workerFile); code != 0 {
		t.Fatalf("code %d, stderr:\n%s", code, s.stderr.String())
	}
	var foundCNAME, foundMX, foundTXT bool
	for _, record := range s.fake.dnsRecords {
		if record.Name == "example.com" && record.Type == "CNAME" && record.Content == fakeTunnelID+".cfargotunnel.com" && record.Proxied {
			foundCNAME = true
		}
		if record.ID == "mx-1" {
			foundMX = true
		}
		if record.ID == "txt-1" {
			foundTXT = true
		}
	}
	if !foundCNAME || !foundMX || !foundTXT {
		t.Fatalf("expected CNAME beside intact MX and TXT records, got %+v", s.fake.dnsRecords)
	}
}

func TestCloudflareVerifiesAnAccountOwnedToken(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.fake.accountToken = true
	s.mustRun()
	if s.fake.count("GET /accounts/"+fakeAccountID+"/tokens/verify") != 1 {
		t.Error("the account's token verify address was not used")
	}
}

func TestCloudflareExplainsARefusedToken(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.secretsToType = []string{"a-token-cloudflare-does-not-know"}
	if code := s.run(s.arguments()...); code != 1 {
		t.Fatalf("code %d, want 1", code)
	}
	if !strings.Contains(s.stderr.String(), "does not accept this API token") {
		t.Errorf("stderr %q", s.stderr.String())
	}
	if len(s.fake.writes()) != 0 || s.vaultKeyCount() != 0 {
		t.Error("a refused token changed something")
	}
	s.requireNoSecret("a-token-cloudflare-does-not-know")
}

func TestCloudflareExplainsAMissingZone(t *testing.T) {
	s := newCloudflareSetUp(t)
	arguments := s.arguments()
	for i, argument := range arguments {
		if argument == "example.com" {
			arguments[i] = "elsewhere.com"
		}
		arguments[i] = strings.ReplaceAll(arguments[i], "example.com", "elsewhere.com")
	}
	if code := s.run(arguments...); code != 1 || !strings.Contains(s.stderr.String(), "cannot see a zone for elsewhere.com") {
		t.Fatalf("code %d, stderr %q", code, s.stderr.String())
	}
}

func TestCloudflareReadsTheTokenFromAPrivateFile(t *testing.T) {
	s := newCloudflareSetUp(t)
	tokenFile := filepath.Join(t.TempDir(), "cloudflare_token")
	if err := os.WriteFile(tokenFile, []byte(fakeCloudflareToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.secretsToType = nil
	s.mustRun("--token-file", tokenFile)
	if len(s.prompts) != 0 {
		t.Errorf("a token file was given, and the command still asked: %q", s.prompts)
	}
	s.requireNoSecret(fakeCloudflareToken)
}

func TestTokenFileMustBePrivate(t *testing.T) {
	directory := t.TempDir()
	for name, test := range map[string]struct {
		mode    os.FileMode
		content string
		want    string
	}{
		"group readable": {0o640, "token", "can be read by other users"},
		"world readable": {0o644, "token", "can be read by other users"},
		"group writable": {0o620, "token", "can be read by other users"},
		"empty":          {0o600, " \n", "is empty"},
	} {
		path := filepath.Join(directory, strings.ReplaceAll(name, " ", "_"))
		if err := os.WriteFile(path, []byte(test.content), test.mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, test.mode); err != nil {
			t.Fatal(err)
		}
		if _, err := readTokenFile(path); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: error %v, want one with %q", name, err, test.want)
		}
	}
	if _, err := readTokenFile(filepath.Join(directory, "missing")); err == nil {
		t.Error("a missing token file was accepted")
	}
	if _, err := readTokenFile(directory); err == nil {
		t.Error("a directory was accepted as a token file")
	}
	private := filepath.Join(directory, "private")
	if err := os.WriteFile(private, []byte("  the-token \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if token, err := readTokenFile(private); err != nil || token != "the-token" {
		t.Errorf("token %q, error %v", token, err)
	}
}

func TestCloudflareTokenFileRefusalStopsBeforeAnyCall(t *testing.T) {
	s := newCloudflareSetUp(t)
	tokenFile := filepath.Join(t.TempDir(), "cloudflare_token")
	if err := os.WriteFile(tokenFile, []byte(fakeCloudflareToken), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tokenFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := s.run(s.arguments("--token-file", tokenFile)...); code != 1 || !strings.Contains(s.stderr.String(), "chmod 600") {
		t.Fatalf("code %d, stderr %q", code, s.stderr.String())
	}
	if s.fake.count("GET") != 0 {
		t.Error("the command called Cloudflare with a token from an unsafe file")
	}
	s.requireNoSecret(fakeCloudflareToken)
}

func TestCloudflareRefusesBadFlags(t *testing.T) {
	s := newCloudflareSetUp(t)
	replace := func(flag, value string) []string {
		arguments := s.arguments()
		for i, argument := range arguments {
			if argument == flag {
				arguments[i+1] = value
				return arguments
			}
		}
		return append(arguments, flag, value)
	}
	for name, test := range map[string]struct {
		arguments []string
		want      string
	}{
		"lock of 7 days":           {replace("--lock-days", "7"), "--lock-days must be at least 8"},
		"bad domain":               {replace("--domain", "not a domain"), "--domain needs a domain"},
		"host outside the domain":  {replace("--apps", "shop=shop.other.com"), "not inside --domain"},
		"no equals sign":           {replace("--apps", "shop.example.com"), "needs the form name=host"},
		"bad app name":             {replace("--apps", "Shop=shop.example.com"), "must be lowercase"},
		"duplicate app":            {replace("--apps", "a=a.example.com,a=b.example.com"), "listed twice"},
		"duplicate host":           {replace("--apps", "a=a.example.com,b=a.example.com"), "listed twice"},
		"bad bucket":               {replace("--apps", "shop=shop.example.com:UPPER"), "uploads bucket"},
		"uploads in backup bucket": {replace("--apps", "shop=shop.example.com:acme-solo-backups"), "uses the backup bucket"},
		"bad backup bucket":        {replace("--backup-bucket", "X"), "--backup-bucket"},
		"missing worker file":      {replace("--worker-file", "/does/not/exist.js"), "cannot read --worker-file"},
		"no apps":                  {replace("--apps", ""), "--apps is required"},
		"token as an argument":     {append(s.arguments(), "--token", "cf-secret"), "flag provided but not defined"},
	} {
		s.secretsToType = []string{fakeCloudflareToken}
		code := s.run(test.arguments...)
		if code == 0 || !strings.Contains(s.stderr.String(), test.want) {
			t.Errorf("%s: code %d, stderr %q, want it to mention %q", name, code, s.stderr.String(), test.want)
		}
	}
	if s.fake.count("GET") != 0 || len(s.prompts) != 0 {
		t.Error("a refused command line still reached Cloudflare or asked for the token")
	}
}

func TestParseApps(t *testing.T) {
	apps, err := parseApps("shop=shop.example.com:acme-shop-uploads, blog=example.com", "example.com")
	if err != nil {
		t.Fatal(err)
	}
	want := []soloApp{{Name: "shop", Host: "shop.example.com", UploadsBucket: "acme-shop-uploads"}, {Name: "blog", Host: "example.com"}}
	if !reflect.DeepEqual(apps, want) {
		t.Errorf("apps: %+v", apps)
	}
}

func TestR2CredentialsFollowCloudflaresRule(t *testing.T) {
	// Cloudflare's documentation: the access key ID is the token's ID, and
	// the secret access key is the SHA-256 hash of the token's value.
	id, secret := r2Credentials(accountToken{ID: "abc", Value: "value"})
	if id != "abc" || secret != "cd42404d52ad55ccfa9aca4adc828aa5800ad9d385a0671fbcbf724118320619" {
		t.Errorf("credentials %q %q", id, secret)
	}
}

func TestCloudflareSummaryFileWritesJSONAndLeavesStdoutClean(t *testing.T) {
	s := newCloudflareSetUp(t)
	summaryPath := filepath.Join(t.TempDir(), "cloudflare-summary.json")
	s.mustRun("--summary-file", summaryPath)
	if s.stdout.Len() != 0 {
		t.Errorf("stdout should be empty with --summary-file, got %q", s.stdout.String())
	}
	raw, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatalf("read summary file: %v", err)
	}
	var summary cloudflareSummary
	if err := json.Unmarshal(raw, &summary); err != nil {
		t.Fatalf("summary file is not valid JSON: %v\n%s", err, raw)
	}
	if summary.AccountID != fakeAccountID || summary.TunnelID != fakeTunnelID {
		t.Errorf("unexpected summary: %+v", summary)
	}
	s.requireNoSecret(s.everySecret()...)
}

type failingVault struct{ err error }

func (f failingVault) keyNames() (map[string]bool, error) { return nil, f.err }
func (f failingVault) set(string, string, bool) error     { return f.err }
func (f failingVault) addRandom(string, int, bool) error  { return f.err }

func TestCloudflareChecksVaultBeforePromptingForToken(t *testing.T) {
	s := newCloudflareSetUp(t)
	s.environment.openVault = func(string) vault { return failingVault{err: fmt.Errorf("vault passphrase missing")} }
	if code := s.run(s.arguments()...); code != 1 {
		t.Fatalf("code %d, want 1", code)
	}
	if len(s.prompts) != 0 {
		t.Errorf("prompted for Cloudflare token even though the vault could not be unlocked: %q", s.prompts)
	}
	if !strings.Contains(s.stderr.String(), "vault passphrase missing") {
		t.Errorf("stderr %q", s.stderr.String())
	}
}

func TestDefaultVaultPassphraseFileFromProjectSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := t.TempDir()

	// Empty / commented project_name returns "".
	if err := os.WriteFile(filepath.Join(repo, "mmx_project_settings.yml"), []byte("project_name: # the setup fills it\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := defaultVaultPassphraseFile(repo); got != "" {
		t.Fatalf("empty project_name returned %q", got)
	}

	// Real project_name returns path only when the passphrase file exists.
	if err := os.WriteFile(filepath.Join(repo, "mmx_project_settings.yml"), []byte("project_name: acme_systems # comment\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := defaultVaultPassphraseFile(repo); got != "" {
		t.Fatalf("missing passphrase file returned %q", got)
	}
	passDir := filepath.Join(home, ".config", "mmx")
	if err := os.MkdirAll(passDir, 0o700); err != nil {
		t.Fatal(err)
	}
	passPath := filepath.Join(passDir, "vault-passphrase-acme_systems")
	if err := os.WriteFile(passPath, []byte("secret-passphrase\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := defaultVaultPassphraseFile(repo); got != passPath {
		t.Fatalf("defaultVaultPassphraseFile = %q, want %q", got, passPath)
	}
}
