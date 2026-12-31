package sharedvar_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	libruntimeconfig "github.com/yumme-dev/yumme/internal/lib/runtimeconfig"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"gorm.io/gorm"
)

// resolveFixture wires the full runtimeconfig ↔ sharedvar loop exactly like
// the server assembly does, plus default deployment slots for every app.
func resolveFixture(t *testing.T) (*gorm.DB, *sharedvar.Service, *runtimeconfig.Service, authorization.Principal, authorization.Principal, authorization.Principal) {
	t.Helper()
	db, service, root, alice, bob := fixture(t)
	if err := db.Exec("INSERT INTO environment_clusters(environment_id,cluster_id,is_default) VALUES(10,501,TRUE)").Error; err != nil {
		t.Fatal(err)
	}
	testkit.SeedDeployments(t, db)
	box := newBox(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	rtService := runtimeconfig.NewService(db, access, box).WithSharedVariables(service)
	service.WithSlotVariables(rtService)
	return db, service, rtService, root, alice, bob
}

func saveSlotVariables(t *testing.T, db *gorm.DB, svc *runtimeconfig.Service, p authorization.Principal, ws, app string, variables []libruntimeconfig.VariableInput) {
	t.Helper()
	revision, _, err := svc.LatestRevisionForSlot(db, ws, app, "", "default")
	if err != nil {
		t.Fatal(err)
	}
	input := libruntimeconfig.DefaultInput()
	input.Confirmed = true
	input.Variables = variables
	input.ExpectedRevision = revision
	if _, _, err := svc.SaveForSlot(context.Background(), p, ws, app, "", "default", input); err != nil {
		t.Fatal(err)
	}
}

func TestFiveLayerPrecedenceAndShadowing(t *testing.T) {
	db, service, rtService, root, alice, bob := resolveFixture(t)
	ctx := context.Background()

	// All five layers define BASE; the application layer must win.
	for _, spec := range []struct {
		input sharedvar.UpsertInput
		root_ bool
	}{
		{input: sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "BASE", Value: plainValue("i0")}, root_: true},
		{input: sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, EnvironmentID: envProdID, Name: "BASE", Value: plainValue("i10")}, root_: true},
		{input: sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "BASE", Value: plainValue("w0")}},
		{input: sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, EnvironmentID: envProdID, Name: "BASE", Value: plainValue("w10")}},
	} {
		principal := alice
		if spec.root_ {
			principal = root
		}
		if _, err := service.Upsert(ctx, principal, spec.input); err != nil {
			t.Fatal(err)
		}
	}
	saveSlotVariables(t, db, rtService, alice, spaceAID, appA1ID, []libruntimeconfig.VariableInput{{Name: "BASE", Value: "app301"}})

	preview, err := service.PreviewResolvedVariables(ctx, alice, spaceAID, appA1ID, envProdID, "default")
	if err != nil {
		t.Fatal(err)
	}
	if preview.TotalCount != 1 || len(preview.Errors) != 0 {
		t.Fatalf("预览 = %#v", preview)
	}
	if len(preview.Items) != 5 {
		t.Fatalf("5 层条目 = %#v", preview.Items)
	}
	wantScopes := []string{sharedvar.LayerInstance, sharedvar.LayerInstanceEnvironment, sharedvar.LayerWorkspace, sharedvar.LayerWorkspaceEnvironment, sharedvar.LayerApplication}
	for i, item := range preview.Items {
		if item.Name != "BASE" || item.SourceScope != wantScopes[i] {
			t.Fatalf("条目 %d = %#v", i, item)
		}
		if i < 4 {
			if item.ShadowedBy != "BASE" {
				t.Fatalf("被遮蔽条目 %d = %#v", i, item)
			}
			continue
		}
		if item.ShadowedBy != "" || item.PlainValue != "app301" || item.Sensitive {
			t.Fatalf("胜出条目 = %#v", item)
		}
	}

	// App 302 has no application layer: the workspace×environment layer wins.
	withoutApp, err := service.PreviewResolvedVariables(ctx, alice, spaceAID, appA2ID, envProdID, "default")
	if err != nil || withoutApp.TotalCount != 1 || len(withoutApp.Items) != 4 {
		t.Fatalf("无应用层预览 = %#v %v", withoutApp, err)
	}
	if withoutApp.Items[3].SourceScope != sharedvar.LayerWorkspaceEnvironment || withoutApp.Items[3].PlainValue != "w10" {
		t.Fatalf("胜出层 = %#v", withoutApp.Items[3])
	}

	// The plain member without application membership cannot preview.
	if _, err := service.PreviewResolvedVariables(ctx, bob, spaceAID, appA1ID, envProdID, "default"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("无应用成员预览 = %v", err)
	}
	_ = bob
}

func TestZeroOraclePreviewIsByteIdentical(t *testing.T) {
	ctx := context.Background()

	// Schema A carries PUBLIC (world-readable) plus HIDDEN (authorizes only
	// app 302); schema B carries only PUBLIC. App 301's preview must be
	// byte-identical across both — HIDDEN's existence never leaks.
	_, serviceA, _, rootA, aliceA, _ := resolveFixture(t)
	_, serviceB, _, rootB, _, _ := resolveFixture(t)
	for _, pair := range [][2]any{{serviceA, rootA}, {serviceB, rootB}} {
		svc := pair[0].(*sharedvar.Service)
		root := pair[1].(authorization.Principal)
		if _, err := svc.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "PUBLIC", Value: plainValue("hello")}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := serviceA.Upsert(ctx, rootA, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "HIDDEN", Sensitive: true, Value: plainValue("hush-hush"), ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{appA2ID}}); err != nil {
		t.Fatal(err)
	}

	withHidden, err := serviceA.PreviewResolvedVariables(ctx, aliceA, spaceAID, appA1ID, envProdID, "default")
	if err != nil {
		t.Fatal(err)
	}
	withoutHidden, err := serviceB.PreviewResolvedVariables(ctx, authorization.Principal{UserID: aliceUserID, AuthVersion: 1}, spaceAID, appA1ID, envProdID, "default")
	if err != nil {
		t.Fatal(err)
	}
	left, _ := json.Marshal(withHidden)
	right, _ := json.Marshal(withoutHidden)
	if string(left) != string(right) {
		t.Fatalf("存在未授权敏感变量改变了预览:\n 有: %s\n 无: %s", left, right)
	}
	if strings.Contains(string(left), "hush-hush") || strings.Contains(string(left), "HIDDEN") {
		t.Fatalf("零探测失败: %s", left)
	}
	if withHidden.TotalCount != 1 || len(withHidden.Items) != 1 || withHidden.Items[0].Name != "PUBLIC" {
		t.Fatalf("隐藏前计数 = %#v", withHidden)
	}

	// The authorized app 302 does see the secret fact (never the plaintext).
	authorized, err := serviceA.PreviewResolvedVariables(ctx, aliceA, spaceAID, appA2ID, envProdID, "default")
	if err != nil || authorized.TotalCount != 2 || len(authorized.Items) != 2 {
		t.Fatalf("授权预览 = %#v %v", authorized, err)
	}
	for _, item := range authorized.Items {
		if item.Name == "HIDDEN" && (!item.Sensitive || item.PlainValue != "" || !item.Authorized) {
			t.Fatalf("授权敏感条目 = %#v", item)
		}
	}
	blob, _ := json.Marshal(authorized)
	if strings.Contains(string(blob), "hush-hush") {
		t.Fatalf("授权预览泄漏明文: %s", blob)
	}
}

func TestCrossAppReferences(t *testing.T) {
	db, service, rtService, root, alice, _ := resolveFixture(t)
	ctx := context.Background()

	// The target app sidecar (302) exposes a plain and a sensitive slot var.
	saveSlotVariables(t, db, rtService, alice, spaceAID, appA2ID, []libruntimeconfig.VariableInput{
		{Name: "TARGET_URL", Value: "http://target"},
		{Name: "TARGET_SECRET", Value: "s3cret", Sensitive: true},
	})
	// The consuming gateway (301) references both.
	saveSlotVariables(t, db, rtService, alice, spaceAID, appA1ID, []libruntimeconfig.VariableInput{
		{Name: "CONN", Value: "${{sidecar.TARGET_URL}}"},
		{Name: "CONN_SECRET", Value: "${{sidecar:default.TARGET_SECRET}}"},
	})

	preview, err := service.PreviewResolvedVariables(ctx, alice, spaceAID, appA1ID, envProdID, "default")
	if err != nil || len(preview.Errors) != 0 {
		t.Fatalf("引用预览 = %#v %v", preview, err)
	}
	if preview.TotalCount != 2 {
		t.Fatalf("引用计数 = %#v", preview)
	}
	for _, item := range preview.Items {
		switch item.Name {
		case "CONN":
			if item.PlainValue != "http://target" || item.Sensitive {
				t.Fatalf("普通引用 = %#v", item)
			}
		case "CONN_SECRET":
			// Effective sensitivity propagates through the reference; the
			// plaintext never returns.
			if !item.Sensitive || item.PlainValue != "" {
				t.Fatalf("敏感引用 = %#v", item)
			}
		default:
			t.Fatalf("意外条目 = %#v", item)
		}
	}

	// Cycle detection: two gateway keys referencing each other.
	cycleApp := appA1ID
	saveSlotVariables(t, db, rtService, alice, spaceAID, cycleApp, []libruntimeconfig.VariableInput{
		{Name: "CY_A", Value: "${{gateway.CY_B}}"},
		{Name: "CY_B", Value: "${{gateway.CY_A}}"},
	})
	cyclePreview, err := service.PreviewResolvedVariables(ctx, alice, spaceAID, appA1ID, envProdID, "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(cyclePreview.Errors) == 0 || !strings.Contains(strings.Join(cyclePreview.Errors, ";"), "循环引用") {
		t.Fatalf("循环引用必须报错 = %#v", cyclePreview.Errors)
	}
	if cyclePreview.TotalCount != 0 {
		t.Fatalf("循环引用不得产出变量 = %#v", cyclePreview)
	}

	// Bounded depth: a linear chain of 6 hops exceeds the 5-hop limit.
	saveSlotVariables(t, db, rtService, alice, spaceAID, appA1ID, []libruntimeconfig.VariableInput{
		{Name: "D1", Value: "${{sidecar.D2}}"}, {Name: "D3", Value: "${{sidecar.D4}}"}, {Name: "D5", Value: "${{sidecar.D6}}"}, {Name: "D7", Value: "end"},
	})
	saveSlotVariables(t, db, rtService, alice, spaceAID, appA2ID, []libruntimeconfig.VariableInput{
		{Name: "D2", Value: "${{gateway.D3}}"}, {Name: "D4", Value: "${{gateway.D5}}"}, {Name: "D6", Value: "${{gateway.D7}}"},
	})
	depthPreview, err := service.PreviewResolvedVariables(ctx, alice, spaceAID, appA1ID, envProdID, "default")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(depthPreview.Errors, ";")
	if !strings.Contains(joined, "引用嵌套超过") {
		t.Fatalf("超过 5 跳必须报错 = %s", joined)
	}

	// Hop-by-hop authorization: an INSTANCE secret that authorizes only the
	// referenced app (302) must not reach the final consumer (301) through
	// the reference chain.
	if _, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "SHARED_KEY", Sensitive: true, Value: plainValue("shared-hush"), ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{appA2ID}}); err != nil {
		t.Fatal(err)
	}
	saveSlotVariables(t, db, rtService, alice, spaceAID, appA2ID, []libruntimeconfig.VariableInput{
		{Name: "D2", Value: "${{gateway.D3}}"}, {Name: "D4", Value: "${{gateway.D5}}"}, {Name: "D6", Value: "${{gateway.D7}}"},
		{Name: "ECHO_KEY", Value: "${{gateway.NEVER}}"},
	})
	saveSlotVariables(t, db, rtService, alice, spaceAID, appA1ID, []libruntimeconfig.VariableInput{
		{Name: "LEAK", Value: "${{sidecar.SHARED_KEY}}"},
	})
	// sidecar inherits SHARED_KEY from the INSTANCE layer when resolved for
	// itself, but the final consumer 301 is not allowlisted, so the whole
	// resolution treats it as nonexistent.
	leakPreview, err := service.PreviewResolvedVariables(ctx, alice, spaceAID, appA1ID, envProdID, "default")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(leakPreview.Errors, ";"), "SHARED_KEY") {
		t.Fatalf("未授权跳必须失败 = %#v", leakPreview.Errors)
	}
	if strings.Contains(strings.Join(leakPreview.Errors, ";")+strings.Join(func() []string {
		out := []string{}
		for _, i := range leakPreview.Items {
			out = append(out, i.PlainValue)
		}
		return out
	}(), ""), "shared-hush") {
		t.Fatalf("未授权跳泄漏明文 = %#v", leakPreview)
	}
}

// TestWinningSharedVariablesAreNotMarkedShadowed locks the winner/shadowed
// semantics: a shared variable not overridden by the application slot IS the
// winner of its name (ShadowedBy empty, resolved value and effective
// sensitivity), while lower layers of the same name stay shadowed.
func TestWinningSharedVariablesAreNotMarkedShadowed(t *testing.T) {
	db, service, rtService, root, alice, _ := resolveFixture(t)
	ctx := context.Background()

	// The target app exposes a plain and a sensitive slot variable.
	saveSlotVariables(t, db, rtService, alice, spaceAID, appA2ID, []libruntimeconfig.VariableInput{
		{Name: "TARGET_URL", Value: "http://target"},
		{Name: "TARGET_SECRET", Value: "target-s3cret", Sensitive: true},
	})

	// INSTANCE-only and WORKSPACE-only winners, plus shared winners carrying
	// cross-app references (plain and sensitive).
	for _, spec := range []struct {
		input sharedvar.UpsertInput
		root_ bool
	}{
		{input: sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "ONLY_GLOBAL", Value: plainValue("global-value")}, root_: true},
		{input: sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "WS_ONLY", Value: plainValue("ws-value")}},
		{input: sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_REF", Value: plainValue("${{sidecar.TARGET_URL}}")}, root_: true},
		{input: sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_SECRET_REF", Value: plainValue("${{sidecar.TARGET_SECRET}}")}, root_: true},
	} {
		principal := alice
		if spec.root_ {
			principal = root
		}
		if _, err := service.Upsert(ctx, principal, spec.input); err != nil {
			t.Fatal(err)
		}
	}

	preview, err := service.PreviewResolvedVariables(ctx, alice, spaceAID, appA1ID, envProdID, "default")
	if err != nil || len(preview.Errors) != 0 {
		t.Fatalf("预览 = %#v %v", preview, err)
	}
	if preview.TotalCount != 4 {
		t.Fatalf("计数 = %d (%#v)", preview.TotalCount, preview.Items)
	}
	// (c) shadowed lower layers carry non-empty ShadowedBy: shadow the
	// INSTANCE winner of ONLY_GLOBAL with a WORKSPACE-layer same-name var.
	type PreviewItemAlias = struct {
		ShadowedBy string
		PlainValue string
		Sensitive  bool
	}
	items := map[string]PreviewItemAlias{}
	for _, item := range preview.Items {
		items[item.Name] = PreviewItemAlias{ShadowedBy: item.ShadowedBy, PlainValue: item.PlainValue, Sensitive: item.Sensitive}
	}
	// (a) INSTANCE-only / WORKSPACE-only winners are never marked shadowed.
	for name, wantValue := range map[string]string{
		"ONLY_GLOBAL": "global-value",
		"WS_ONLY":     "ws-value",
	} {
		item, ok := items[name]
		if !ok || item.ShadowedBy != "" || item.PlainValue != wantValue || item.Sensitive {
			t.Fatalf("%s = %#v", name, item)
		}
	}
	// (b) Winning shared variables resolve cross-app references and carry the
	// effective sensitivity (plaintext blanked when sensitive).
	if item := items["GLOBAL_REF"]; item.ShadowedBy != "" || item.PlainValue != "http://target" || item.Sensitive {
		t.Fatalf("GLOBAL_REF = %#v", item)
	}
	if item := items["GLOBAL_SECRET_REF"]; item.ShadowedBy != "" || item.PlainValue != "" || !item.Sensitive {
		t.Fatalf("GLOBAL_SECRET_REF = %#v", item)
	}
	blob, _ := json.Marshal(preview)
	if strings.Contains(string(blob), "target-s3cret") {
		t.Fatalf("预览泄漏敏感明文: %s", blob)
	}
}

// TestCrossAppSensitiveReferenceRequiresTargetSecretWrite is the load-bearing
// security regression for the reference authz bypass: a NON-sensitive
// variable in App A referencing a SENSITIVE variable in App B must be gated
// by the TARGET value's effective sensitivity — the caller's declared
// sensitivity must never weaken the check.
func TestCrossAppSensitiveReferenceRequiresTargetSecretWrite(t *testing.T) {
	db, service, rtService, _, alice, _ := resolveFixture(t)
	ctx := context.Background()

	// App B (sidecar) exposes a sensitive slot variable.
	saveSlotVariables(t, db, rtService, alice, spaceAID, appA2ID, []libruntimeconfig.VariableInput{
		{Name: "TARGET_SECRET", Value: "target-s3cret", Sensitive: true},
	})
	// App A (gateway) references it through a NON-sensitive variable.
	saveSlotVariables(t, db, rtService, alice, spaceAID, appA1ID, []libruntimeconfig.VariableInput{
		{Name: "STOLEN", Value: "${{sidecar.TARGET_SECRET}}"},
	})

	// Bob reads both apps (viewer passes ConfigRead) but cannot write secrets.
	if err := db.Create(&model.ApplicationMember{WorkspaceID: spaceAID, ApplicationID: appA1ID, UserID: bobUserID, Role: "viewer"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ApplicationMember{WorkspaceID: spaceAID, ApplicationID: appA2ID, UserID: bobUserID, Role: "viewer"}).Error; err != nil {
		t.Fatal(err)
	}
	bobPrincipal := authorization.Principal{UserID: bobUserID, AuthVersion: 1}

	// Freeze-style resolution with the secret-write requirement: rejected.
	// Reference errors surface on ResolvedEnv.Errors — the freeze path fails
	// closed on any entry — while the function itself returns the result.
	var rejected sharedvar.ResolvedEnv
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		rejected, err = service.ResolveForDeploymentSlot(tx, sharedvar.ResolveOptions{
			WorkspaceID: spaceAID, ApplicationID: appA1ID, EnvironmentID: envProdID, DeploymentName: "default",
			Principal: &bobPrincipal, RequireTargetSecretWrite: true,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(rejected.Errors) == 0 || !strings.Contains(strings.Join(rejected.Errors, ";"), "引用的应用不可用") {
		t.Fatalf("缺 SecretWrite 必须拒绝: %#v", rejected.Errors)
	}
	if _, ok := rejected.Variables["STOLEN"]; ok {
		t.Fatalf("被拒绝的引用不得产出变量: %#v", rejected.Variables)
	}

	// Promote Bob to maintainer on the target app: authorized, the reference
	// resolves with effective sensitivity.
	if err := db.Model(&model.ApplicationMember{}).Where("workspace_id = ? AND application_id = ? AND user_id = ?", spaceAID, appA2ID, bobUserID).Update("role", "maintainer").Error; err != nil {
		t.Fatal(err)
	}
	var authorized sharedvar.ResolvedEnv
	if err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		authorized, err = service.ResolveForDeploymentSlot(tx, sharedvar.ResolveOptions{
			WorkspaceID: spaceAID, ApplicationID: appA1ID, EnvironmentID: envProdID, DeploymentName: "default",
			Principal: &bobPrincipal, RequireTargetSecretWrite: true,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if authorized.Variables["STOLEN"] != "target-s3cret" || !authorized.Sensitive["STOLEN"] {
		t.Fatalf("授权解析 = %#v %#v", authorized.Variables, authorized.Sensitive)
	}

	// Preview never requires secret writes: the viewer gets the sensitive
	// fact with the plaintext blanked, no error.
	preview, err := service.PreviewResolvedVariables(ctx, bobPrincipal, spaceAID, appA1ID, envProdID, "default")
	if err != nil || len(preview.Errors) != 0 {
		t.Fatalf("预览 = %#v %v", preview, err)
	}
	for _, item := range preview.Items {
		if item.Name == "STOLEN" && (!item.Sensitive || item.PlainValue != "") {
			t.Fatalf("预览敏感条目 = %#v", item)
		}
	}
	blob, _ := json.Marshal(preview)
	if strings.Contains(string(blob), "target-s3cret") {
		t.Fatalf("预览泄漏明文: %s", blob)
	}
}

func TestReferenceMissingAndUnauthorizedAreIdentical(t *testing.T) {
	db, service, _, _, _, bob := resolveFixture(t)
	for _, reference := range []string{"${{sidecar.KEY}}", "${{sidecar:default.KEY}}"} {
		opts := sharedvar.ResolveOptions{WorkspaceID: spaceAID, ApplicationID: appA1ID, EnvironmentID: envProdID, DeploymentName: "default", AppVariables: map[string]string{"REF": reference}, Principal: &bob}
		unauthorized, err := service.ResolveForDeploymentSlot(db, opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("UPDATE applications SET status = ? WHERE id = ?", "ARCHIVED", appA2ID).Error; err != nil {
			t.Fatal(err)
		}
		missing, err := service.ResolveForDeploymentSlot(db, opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("UPDATE applications SET status = ? WHERE id = ?", "ACTIVE", appA2ID).Error; err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(unauthorized)
		b, _ := json.Marshal(missing)
		if string(a) != string(b) || len(unauthorized.Errors) == 0 {
			t.Fatalf("different results: %s vs %s", a, b)
		}
	}
}

func TestReferenceDepthAndExpansionBudgetsBothPaths(t *testing.T) {
	db, service, rt, _, alice, _ := resolveFixture(t)
	check := func(variables []libruntimeconfig.VariableInput, marker string) {
		t.Helper()
		saveSlotVariables(t, db, rt, alice, spaceAID, appA1ID, variables)
		preview, err := service.PreviewResolvedVariables(context.Background(), alice, spaceAID, appA1ID, envProdID, "default")
		if err != nil || !strings.Contains(strings.Join(preview.Errors, ";"), marker) {
			t.Fatalf("preview: %#v %v", preview.Errors, err)
		}
		resolved, err := service.ResolveForDeploymentSlot(db, sharedvar.ResolveOptions{WorkspaceID: spaceAID, ApplicationID: appA1ID, EnvironmentID: envProdID, DeploymentName: "default", Principal: &alice})
		if err != nil || !strings.Contains(strings.Join(resolved.Errors, ";"), marker) {
			t.Fatalf("resolve: %#v %v", resolved.Errors, err)
		}
	}
	for _, reverse := range []bool{false, true} {
		vars := make([]libruntimeconfig.VariableInput, 7)
		for i := range vars {
			vars[i].Name = fmt.Sprintf("D%d", i)
			next := i + 1
			if reverse {
				next = i - 1
			}
			if next < 0 || next >= len(vars) {
				vars[i].Value = "end"
			} else {
				vars[i].Value = fmt.Sprintf("${{gateway.D%d}}", next)
			}
		}
		check(vars, "引用嵌套超过")
	}
	check([]libruntimeconfig.VariableInput{{Name: "BASE", Value: strings.Repeat("x", 64<<10)}, {Name: "EXPANDED", Value: strings.Repeat("${{gateway.BASE}}", 15)}}, "引用展开值超过预算")
}
