package clientcli

import (
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// outputFormat resolves the effective --output value; the persistent flag
// defaults to "json" and PersistentPreRunE only accepts json|table.
func outputFormat(cmd *cobra.Command) string {
	format, err := cmd.Flags().GetString("output")
	if err != nil || format == "" {
		return "json"
	}
	return format
}

// tableMode reports whether --output table is active for this command run.
func tableMode(cmd *cobra.Command) bool { return outputFormat(cmd) == "table" }

// tableCell makes one value safe for a fixed-width table cell: tabs and
// newlines become spaces so tabwriter alignment cannot be broken by content.
func tableCell(value string) string {
	return strings.NewReplacer("\t", " ", "\r", " ", "\n", " ").Replace(value)
}

// formatBool renders booleans as compact fixed tokens.
func formatBool(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

// compactJSON renders one arbitrary value as a single-line JSON cell.
func compactJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return tableCell(string(data))
}

// compactProtoJSON renders one proto message as a single-line JSON cell using
// the same protojson options as the json output mode.
func compactProtoJSON(message proto.Message) string {
	if message == nil {
		return ""
	}
	data, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(message)
	if err != nil {
		return ""
	}
	return tableCell(strings.TrimSpace(string(data)))
}

// tableColumn describes one rendered column: header text plus a cell extractor.
type tableColumn[T any] struct {
	header string
	cell   func(T) string
}

// renderTableRows writes an aligned tabwriter table for the given rows.
func renderTableRows[T any](cmd *cobra.Command, rows []T, columns []tableColumn[T]) error {
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
	headers := make([]string, 0, len(columns))
	for _, column := range columns {
		headers = append(headers, column.header)
	}
	if _, err := fmt.Fprintln(tw, strings.Join(headers, "\t")); err != nil {
		return err
	}
	for _, row := range rows {
		cells := make([]string, 0, len(columns))
		for _, column := range columns {
			cells = append(cells, tableCell(column.cell(row)))
		}
		if _, err := fmt.Fprintln(tw, strings.Join(cells, "\t")); err != nil {
			return err
		}
	}
	return tw.Flush()
}

// renderTable dispatches --output table rendering: typed layouts for the
// common list/get responses, a protobuf-descriptor fallback for everything
// else. Renderers only project public fields; write-only secret fields are
// never selected as columns.
func renderTable(cmd *cobra.Command, value any) error {
	switch message := value.(type) {
	case *platformv1.ListWorkspacesResponse:
		return renderTableRows(cmd, message.GetWorkspaces(), []tableColumn[*platformv1.Workspace]{
			{"ID", func(w *platformv1.Workspace) string { return w.GetId() }},
			{"NAME", func(w *platformv1.Workspace) string { return w.GetName() }},
			{"SLUG", func(w *platformv1.Workspace) string { return w.GetSlug() }},
			{"STATUS", func(w *platformv1.Workspace) string { return w.GetStatus() }},
			{"ROLE", func(w *platformv1.Workspace) string { return w.GetRole() }},
			{"APPS", func(w *platformv1.Workspace) string { return fmt.Sprint(w.GetActiveApplicationCount()) }},
		})
	case *platformv1.ListApplicationsResponse:
		return renderTableRows(cmd, message.GetApplications(), []tableColumn[*platformv1.Application]{
			{"ID", func(a *platformv1.Application) string { return a.GetId() }},
			{"NAME", func(a *platformv1.Application) string { return a.GetName() }},
			{"STATUS", func(a *platformv1.Application) string { return a.GetStatus() }},
			{"MODE", func(a *platformv1.Application) string { return a.GetDeployMode() }},
			{"TEMPLATE", func(a *platformv1.Application) string { return a.GetTemplateId() }},
			{"STATE", func(a *platformv1.Application) string { return a.GetSummary().GetObservedState() }},
			{"DOMAIN", func(a *platformv1.Application) string { return a.GetSummary().GetDefaultDomain() }},
		})
	case *platformv1.ListEnvironmentsResponse:
		return renderTableRows(cmd, message.GetEnvironments(), []tableColumn[*platformv1.Environment]{
			{"ID", func(e *platformv1.Environment) string { return e.GetId() }},
			{"SLUG", func(e *platformv1.Environment) string { return e.GetSlug() }},
			{"NAME", func(e *platformv1.Environment) string { return e.GetName() }},
			{"DEFAULT", func(e *platformv1.Environment) string { return formatBool(e.GetIsDefault()) }},
			{"CLUSTER", func(e *platformv1.Environment) string { return e.GetDefaultClusterName() }},
			{"BASE_DOMAIN", func(e *platformv1.Environment) string { return e.GetBaseDomain() }},
		})
	case *platformv1.ListBuildsResponse:
		return renderTableRows(cmd, message.GetBuilds(), buildColumns())
	case *platformv1.GetBuildResponse:
		if build := message.GetBuild(); build != nil {
			return renderTableRows(cmd, []*platformv1.Build{build}, buildColumns())
		}
	case *platformv1.ListTemplatesResponse:
		return renderTableRows(cmd, message.GetTemplates(), templateColumns())
	case *platformv1.GetTemplateResponse:
		if template := message.GetTemplate(); template != nil {
			return renderTableRows(cmd, []*platformv1.CatalogTemplate{template}, templateColumns())
		}
	case *platformv1.DeployTemplateResponse:
		application := message.GetApplication()
		operation := message.GetOperation()
		return renderTableRows(cmd, []*platformv1.DeployTemplateResponse{message}, []tableColumn[*platformv1.DeployTemplateResponse]{
			{"APP_ID", func(*platformv1.DeployTemplateResponse) string { return application.GetId() }},
			{"APP_NAME", func(*platformv1.DeployTemplateResponse) string { return application.GetName() }},
			{"OPERATION_ID", func(*platformv1.DeployTemplateResponse) string { return operation.GetId() }},
			{"STATE", func(*platformv1.DeployTemplateResponse) string { return operation.GetState() }},
		})
	case *platformv1.GetBackupPolicyResponse:
		policy := message.GetPolicy()
		return renderTableRows(cmd, []*platformv1.GetBackupPolicyResponse{message}, []tableColumn[*platformv1.GetBackupPolicyResponse]{
			{"SUPPORTED", func(*platformv1.GetBackupPolicyResponse) string { return formatBool(message.GetSupported()) }},
			{"ENGINE", func(*platformv1.GetBackupPolicyResponse) string { return message.GetEngine() }},
			{"ENABLED", func(*platformv1.GetBackupPolicyResponse) string { return formatBool(policy.GetEnabled()) }},
			{"CRON", func(*platformv1.GetBackupPolicyResponse) string { return policy.GetCronExpr() }},
			{"RETENTION", func(*platformv1.GetBackupPolicyResponse) string { return fmt.Sprint(policy.GetRetentionCount()) }},
			{"TARGET", func(*platformv1.GetBackupPolicyResponse) string {
				return backupTargetCell(policy.GetStorageTargetId(), policy.GetStorageTargetName())
			}},
			{"ENCRYPT", func(*platformv1.GetBackupPolicyResponse) string { return formatBool(policy.GetEncryptBackups()) }},
			{"REVISION", func(*platformv1.GetBackupPolicyResponse) string { return fmt.Sprint(policy.GetRevision()) }},
			{"REASON", func(*platformv1.GetBackupPolicyResponse) string { return message.GetUnsupportedReason() }},
		})
	case *platformv1.SaveBackupPolicyResponse:
		if policy := message.GetPolicy(); policy != nil {
			return renderTableRows(cmd, []*platformv1.BackupPolicy{policy}, backupPolicyColumns())
		}
	case *platformv1.CreateBackupResponse:
		if backup := message.GetBackup(); backup != nil {
			return renderTableRows(cmd, []*platformv1.BackupRecord{backup}, backupColumns())
		}
	case *platformv1.ListBackupsResponse:
		return renderTableRows(cmd, message.GetBackups(), backupColumns())
	case *platformv1.CreateRestoreResponse:
		if restore := message.GetRestore(); restore != nil {
			return renderTableRows(cmd, []*platformv1.RestoreRecord{restore}, restoreColumns())
		}
	case *platformv1.ListRestoresResponse:
		return renderTableRows(cmd, message.GetRestores(), restoreColumns())
	case *platformv1.ListStorageTargetsResponse:
		return renderTableRows(cmd, message.GetTargets(), storageTargetColumns())
	case *platformv1.GetStorageTargetResponse:
		if target := message.GetTarget(); target != nil {
			return renderTableRows(cmd, []*platformv1.StorageTarget{target}, storageTargetColumns())
		}
	case *platformv1.ListAvailableStorageTargetsResponse:
		return renderTableRows(cmd, message.GetTargets(), []tableColumn[*platformv1.StorageTargetSummary]{
			{"ID", func(t *platformv1.StorageTargetSummary) string { return t.GetId() }},
			{"NAME", func(t *platformv1.StorageTargetSummary) string { return t.GetName() }},
			{"PROVIDER", func(t *platformv1.StorageTargetSummary) string { return t.GetProvider() }},
			{"STATUS", func(t *platformv1.StorageTargetSummary) string { return t.GetStatus() }},
			{"BUILTIN", func(t *platformv1.StorageTargetSummary) string { return formatBool(t.GetIsBuiltin()) }},
			{"ENCRYPTION", func(t *platformv1.StorageTargetSummary) string { return t.GetEncryptionMode() }},
			{"KEY_HINT", func(t *platformv1.StorageTargetSummary) string { return t.GetAccessKeyHint() }},
		})
	case *platformv1.GetGitSourceResponse:
		if source := message.GetSource(); source != nil {
			return renderTableRows(cmd, []*platformv1.GitSource{source}, gitSourceColumns())
		}
	case *platformv1.SaveGitSourceResponse:
		// webhook_secret is deliberately not a table column: secrets only
		// surface in --output json, exactly as the server contract returns.
		if source := message.GetSource(); source != nil {
			return renderTableRows(cmd, []*platformv1.GitSource{source}, gitSourceColumns())
		}
	case *platformv1.RotateWebhookSecretResponse:
		if source := message.GetSource(); source != nil {
			return renderTableRows(cmd, []*platformv1.GitSource{source}, gitSourceColumns())
		}
	case *platformv1.TriggerGitBuildResponse:
		if build := message.GetBuild(); build != nil {
			return renderTableRows(cmd, []*platformv1.Build{build}, buildColumns())
		}
	case *platformv1.ListSharedVariablesResponse:
		return renderTableRows(cmd, message.GetVariables(), sharedVariableColumns())
	case *platformv1.UpsertSharedVariableResponse:
		if variable := message.GetVariable(); variable != nil {
			return renderTableRows(cmd, []*platformv1.SharedVariable{variable}, sharedVariableColumns())
		}
	case *platformv1.PreviewResolvedVariablesResponse:
		return renderTableRows(cmd, message.GetVariables(), []tableColumn[*platformv1.SharedVariablePreviewItem]{
			{"NAME", func(v *platformv1.SharedVariablePreviewItem) string { return v.GetName() }},
			{"SOURCE", func(v *platformv1.SharedVariablePreviewItem) string { return v.GetSourceScope() }},
			{"ENVIRONMENT", func(v *platformv1.SharedVariablePreviewItem) string { return v.GetSourceEnvironmentId() }},
			{"SENSITIVE", func(v *platformv1.SharedVariablePreviewItem) string { return formatBool(v.GetSensitive()) }},
			{"VALUE", func(v *platformv1.SharedVariablePreviewItem) string { return v.GetPlainValue() }},
			{"AUTHORIZED", func(v *platformv1.SharedVariablePreviewItem) string { return formatBool(v.GetAuthorized()) }},
			{"SHADOWED_BY", func(v *platformv1.SharedVariablePreviewItem) string { return v.GetShadowedBy() }},
		})
	case *platformv1.ListClustersResponse:
		return renderTableRows(cmd, message.GetClusters(), []tableColumn[*platformv1.Cluster]{
			{"ID", func(c *platformv1.Cluster) string { return c.GetId() }},
			{"NAME", func(c *platformv1.Cluster) string { return c.GetName() }},
			{"STATUS", func(c *platformv1.Cluster) string { return c.GetStatus() }},
			{"OS", func(c *platformv1.Cluster) string { return c.GetOs() }},
			{"ARCH", func(c *platformv1.Cluster) string { return c.GetArch() }},
			{"BUILD", func(c *platformv1.Cluster) string { return formatBool(c.GetBuildReady()) }},
			{"RUNTIME", func(c *platformv1.Cluster) string { return formatBool(c.GetRuntimeReady()) }},
			{"CAPACITY", func(c *platformv1.Cluster) string { return fmt.Sprint(c.GetEffectiveCapacity()) }},
			{"LAST_SEEN", func(c *platformv1.Cluster) string { return c.GetLastSeen() }},
		})
	case *platformv1.ListClusterMachinesResponse:
		return renderTableRows(cmd, message.GetMachines(), machineColumns())
	case *platformv1.ListRegistriesResponse:
		return renderTableRows(cmd, message.GetRegistries(), []tableColumn[*platformv1.RegistryConnection]{
			{"ID", func(r *platformv1.RegistryConnection) string { return r.GetId() }},
			{"NAME", func(r *platformv1.RegistryConnection) string { return r.GetName() }},
			{"PROVIDER", func(r *platformv1.RegistryConnection) string { return r.GetProvider() }},
			{"STATUS", func(r *platformv1.RegistryConnection) string { return r.GetStatus() }},
			{"URL", func(r *platformv1.RegistryConnection) string { return r.GetUrl() }},
			{"CACHE", func(r *platformv1.RegistryConnection) string { return r.GetCacheMode() }},
			{"VERIFIED", func(r *platformv1.RegistryConnection) string { return r.GetVerifiedAt() }},
		})
	case *platformv1.ListNotificationChannelsResponse:
		return renderTableRows(cmd, message.GetChannels(), []tableColumn[*platformv1.NotificationChannel]{
			{"ID", func(c *platformv1.NotificationChannel) string { return c.GetId() }},
			{"NAME", func(c *platformv1.NotificationChannel) string { return c.GetName() }},
			{"TYPE", func(c *platformv1.NotificationChannel) string { return c.GetChannelType() }},
			{"ENABLED", func(c *platformv1.NotificationChannel) string { return formatBool(c.GetEnabled()) }},
			{"SCOPE", func(c *platformv1.NotificationChannel) string { return c.GetScopeMode() }},
			{"EVENTS", func(c *platformv1.NotificationChannel) string { return strings.Join(c.GetEvents(), ",") }},
			{"SUMMARY", func(c *platformv1.NotificationChannel) string { return c.GetConfigSummary() }},
		})
	}
	return renderGenericTable(cmd, value)
}

func buildColumns() []tableColumn[*platformv1.Build] {
	return []tableColumn[*platformv1.Build]{
		{"ID", func(b *platformv1.Build) string { return b.GetId() }},
		{"STATE", func(b *platformv1.Build) string { return b.GetState() }},
		{"STAGE", func(b *platformv1.Build) string { return b.GetStage() }},
		{"SOURCE", func(b *platformv1.Build) string { return b.GetSourceType() }},
		{"BRANCH", func(b *platformv1.Build) string { return b.GetGitBranch() }},
		{"COMMIT", func(b *platformv1.Build) string { return b.GetGitCommitSha() }},
		{"ARTIFACT", func(b *platformv1.Build) string { return b.GetArtifact().GetId() }},
		{"CREATED", func(b *platformv1.Build) string { return b.GetCreatedAt() }},
	}
}

func templateColumns() []tableColumn[*platformv1.CatalogTemplate] {
	return []tableColumn[*platformv1.CatalogTemplate]{
		{"SLUG", func(t *platformv1.CatalogTemplate) string { return t.GetId() }},
		{"NAME", func(t *platformv1.CatalogTemplate) string { return t.GetName() }},
		{"CATEGORY", func(t *platformv1.CatalogTemplate) string { return t.GetCategory() }},
		{"RUNTIME", func(t *platformv1.CatalogTemplate) string { return t.GetRuntimeType() }},
		{"PORT", func(t *platformv1.CatalogTemplate) string { return fmt.Sprint(t.GetPort()) }},
		{"VERSION", func(t *platformv1.CatalogTemplate) string { return t.GetDefaultVersion() }},
		{"SOURCE", func(t *platformv1.CatalogTemplate) string { return t.GetSource() }},
		{"ENABLED", func(t *platformv1.CatalogTemplate) string { return formatBool(t.GetEnabled()) }},
		{"SUMMARY", func(t *platformv1.CatalogTemplate) string { return t.GetSummary() }},
	}
}

func backupPolicyColumns() []tableColumn[*platformv1.BackupPolicy] {
	return []tableColumn[*platformv1.BackupPolicy]{
		{"ID", func(p *platformv1.BackupPolicy) string { return p.GetId() }},
		{"ENABLED", func(p *platformv1.BackupPolicy) string { return formatBool(p.GetEnabled()) }},
		{"ENGINE", func(p *platformv1.BackupPolicy) string { return p.GetEngine() }},
		{"CRON", func(p *platformv1.BackupPolicy) string { return p.GetCronExpr() }},
		{"RETENTION", func(p *platformv1.BackupPolicy) string { return fmt.Sprint(p.GetRetentionCount()) }},
		{"TARGET", func(p *platformv1.BackupPolicy) string {
			return backupTargetCell(p.GetStorageTargetId(), p.GetStorageTargetName())
		}},
		{"ENCRYPT", func(p *platformv1.BackupPolicy) string { return formatBool(p.GetEncryptBackups()) }},
		{"NEXT_RUN", func(p *platformv1.BackupPolicy) string { return p.GetNextRunAt() }},
		{"REVISION", func(p *platformv1.BackupPolicy) string { return fmt.Sprint(p.GetRevision()) }},
	}
}

func backupTargetCell(targetID, targetName string) string {
	if targetName != "" {
		return targetName
	}
	if targetID == "" {
		return "builtin"
	}
	return targetID
}

func backupColumns() []tableColumn[*platformv1.BackupRecord] {
	return []tableColumn[*platformv1.BackupRecord]{
		{"ID", func(b *platformv1.BackupRecord) string { return b.GetId() }},
		{"STATE", func(b *platformv1.BackupRecord) string { return b.GetState() }},
		{"ENGINE", func(b *platformv1.BackupRecord) string { return b.GetEngine() }},
		{"TRIGGER", func(b *platformv1.BackupRecord) string { return b.GetTriggerType() }},
		{"SIZE", func(b *platformv1.BackupRecord) string { return fmt.Sprint(b.GetSizeBytes()) }},
		{"ENCRYPTED", func(b *platformv1.BackupRecord) string { return formatBool(b.GetIsEncrypted()) }},
		{"TARGET", func(b *platformv1.BackupRecord) string {
			return backupTargetCell(b.GetStorageTargetId(), b.GetStorageTargetName())
		}},
		{"CREATED", func(b *platformv1.BackupRecord) string { return b.GetCreatedAt() }},
	}
}

func restoreColumns() []tableColumn[*platformv1.RestoreRecord] {
	return []tableColumn[*platformv1.RestoreRecord]{
		{"ID", func(r *platformv1.RestoreRecord) string { return r.GetId() }},
		{"BACKUP", func(r *platformv1.RestoreRecord) string { return r.GetBackupId() }},
		{"STATE", func(r *platformv1.RestoreRecord) string { return r.GetState() }},
		{"ENGINE", func(r *platformv1.RestoreRecord) string { return r.GetEngine() }},
		{"CREATED", func(r *platformv1.RestoreRecord) string { return r.GetCreatedAt() }},
	}
}

func storageTargetColumns() []tableColumn[*platformv1.StorageTarget] {
	return []tableColumn[*platformv1.StorageTarget]{
		{"ID", func(t *platformv1.StorageTarget) string { return t.GetId() }},
		{"NAME", func(t *platformv1.StorageTarget) string { return t.GetName() }},
		{"PROVIDER", func(t *platformv1.StorageTarget) string { return t.GetProvider() }},
		{"STATUS", func(t *platformv1.StorageTarget) string { return t.GetStatus() }},
		{"BUILTIN", func(t *platformv1.StorageTarget) string { return formatBool(t.GetIsBuiltin()) }},
		{"ENCRYPTION", func(t *platformv1.StorageTarget) string { return t.GetEncryptionMode() }},
		{"BUCKET", func(t *platformv1.StorageTarget) string { return t.GetBucket() }},
		{"VERIFIED", func(t *platformv1.StorageTarget) string { return t.GetVerifiedAt() }},
	}
}

func gitSourceColumns() []tableColumn[*platformv1.GitSource] {
	return []tableColumn[*platformv1.GitSource]{
		{"REPO", func(s *platformv1.GitSource) string { return s.GetRepoUrl() }},
		{"BRANCH", func(s *platformv1.GitSource) string { return s.GetBranch() }},
		{"AUTH", func(s *platformv1.GitSource) string { return s.GetAuthType() }},
		{"USERNAME", func(s *platformv1.GitSource) string { return s.GetUsername() }},
		{"HAS_TOKEN", func(s *platformv1.GitSource) string { return formatBool(s.GetHasToken()) }},
		{"AUTO_DEPLOY", func(s *platformv1.GitSource) string { return formatBool(s.GetAutoDeploy()) }},
		{"WEBHOOK", func(s *platformv1.GitSource) string { return formatBool(s.GetWebhookEnabled()) }},
		{"LAST_COMMIT", func(s *platformv1.GitSource) string { return s.GetLastCommitSha() }},
	}
}

func sharedVariableColumns() []tableColumn[*platformv1.SharedVariable] {
	return []tableColumn[*platformv1.SharedVariable]{
		{"ID", func(v *platformv1.SharedVariable) string { return v.GetId() }},
		{"SCOPE", func(v *platformv1.SharedVariable) string { return v.GetScopeType() }},
		{"ENVIRONMENT", func(v *platformv1.SharedVariable) string { return v.GetEnvironmentId() }},
		{"NAME", func(v *platformv1.SharedVariable) string { return v.GetName() }},
		{"SENSITIVE", func(v *platformv1.SharedVariable) string { return formatBool(v.GetSensitive()) }},
		{"HAS_VALUE", func(v *platformv1.SharedVariable) string { return formatBool(v.GetHasValue()) }},
		{"CONSUMERS", func(v *platformv1.SharedVariable) string { return v.GetConsumerScopeMode() }},
		{"REVISION", func(v *platformv1.SharedVariable) string { return fmt.Sprint(v.GetRevision()) }},
	}
}

func machineColumns() []tableColumn[*platformv1.ClusterMachine] {
	return []tableColumn[*platformv1.ClusterMachine]{
		{"UID", func(m *platformv1.ClusterMachine) string { return m.GetUid() }},
		{"NAME", func(m *platformv1.ClusterMachine) string { return m.GetName() }},
		{"READY", func(m *platformv1.ClusterMachine) string { return formatBool(m.GetReady()) }},
		{"BUILD_ROLE", func(m *platformv1.ClusterMachine) string { return m.GetBuildRole() }},
		{"CONCURRENCY", func(m *platformv1.ClusterMachine) string { return fmt.Sprint(m.GetEffectiveBuildConcurrency()) }},
		{"ACTIVE_BUILDS", func(m *platformv1.ClusterMachine) string { return fmt.Sprint(m.GetActiveBuilds()) }},
		{"CPU_M", func(m *platformv1.ClusterMachine) string { return fmt.Sprint(m.GetAllocatableCpuMillis()) }},
		{"MEM_MIB", func(m *platformv1.ClusterMachine) string { return fmt.Sprint(m.GetAllocatableMemoryMib()) }},
	}
}

// renderGenericTable is the fallback for responses without a typed layout.
// Proto messages are projected through their descriptor (declaration order,
// protojson cell values); other values round-trip through encoding/json and
// render either as an object list, a KEY/VALUE pair table, or a value column.
func renderGenericTable(cmd *cobra.Command, value any) error {
	if message, ok := value.(proto.Message); ok {
		return renderGenericProtoTable(cmd, message)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	switch content := decoded.(type) {
	case []any:
		return renderDecodedRows(cmd, content)
	case map[string]any:
		return renderKeyValueTable(cmd, content)
	default:
		return renderTableRows(cmd, []any{decoded}, []tableColumn[any]{{"VALUE", func(v any) string { return compactJSON(v) }}})
	}
}

// renderGenericProtoTable projects one proto response: when exactly one
// repeated message field exists its elements become the rows, otherwise the
// message renders as a single KEY/VALUE row.
func renderGenericProtoTable(cmd *cobra.Command, message proto.Message) error {
	reflectMessage := message.ProtoReflect()
	for i := 0; i < reflectMessage.Descriptor().Fields().Len(); i++ {
		field := reflectMessage.Descriptor().Fields().Get(i)
		if !field.IsList() && !field.IsMap() {
			continue
		}
		if field.IsMap() || field.Message() == nil {
			// Map and repeated-scalar fields project through the KEY/VALUE fallback below.
			continue
		}
		list := reflectMessage.Get(field).List()
		if !list.IsValid() {
			continue
		}
		// Repeated messages become rows keyed by a deterministic field order.
		elementDescriptor := field.Message()
		fields := make([]protoreflect.FieldDescriptor, 0, elementDescriptor.Fields().Len())
		for j := 0; j < elementDescriptor.Fields().Len(); j++ {
			elementField := elementDescriptor.Fields().Get(j)
			if !elementField.IsMap() {
				fields = append(fields, elementField)
			}
		}
		headers := make([]string, 0, len(fields))
		for _, elementField := range fields {
			headers = append(headers, string(elementField.Name()))
		}
		rows := make([]protoreflect.Message, 0, list.Len())
		for j := 0; j < list.Len(); j++ {
			element := list.Get(j).Message()
			if element.IsValid() {
				rows = append(rows, element)
			}
		}
		columns := make([]tableColumn[protoreflect.Message], 0, len(fields))
		for _, elementField := range fields {
			column := elementField
			columns = append(columns, tableColumn[protoreflect.Message]{
				string(column.Name()),
				func(element protoreflect.Message) string { return protoValueCell(column, element.Get(column)) },
			})
		}
		return renderTableRows(cmd, rows, columns)
	}
	// No usable repeated field: single-row KEY/VALUE projection of the fields.
	type pair struct {
		key   string
		value string
	}
	pairs := make([]pair, 0, reflectMessage.Descriptor().Fields().Len())
	for i := 0; i < reflectMessage.Descriptor().Fields().Len(); i++ {
		field := reflectMessage.Descriptor().Fields().Get(i)
		if !reflectMessage.Has(field) {
			continue
		}
		pairs = append(pairs, pair{string(field.Name()), protoValueCell(field, reflectMessage.Get(field))})
	}
	return renderTableRows(cmd, pairs, []tableColumn[pair]{
		{"KEY", func(p pair) string { return p.key }},
		{"VALUE", func(p pair) string { return p.value }},
	})
}

// protoValueCell renders one protobuf field value as a table cell; the field
// descriptor (not the value) classifies the kind because protoreflect.Value
// no longer exposes Kind in current protobuf releases.
func protoValueCell(field protoreflect.FieldDescriptor, value protoreflect.Value) string {
	switch {
	case field.IsList():
		items := make([]string, 0, value.List().Len())
		for i := 0; i < value.List().Len(); i++ {
			items = append(items, protoValueCell(field, value.List().Get(i)))
		}
		return strings.Join(items, ",")
	case field.Kind() == protoreflect.MessageKind:
		message := value.Message()
		if !message.IsValid() {
			return ""
		}
		if protoMessage, ok := message.Interface().(proto.Message); ok {
			return compactProtoJSON(protoMessage)
		}
		return compactJSON(message.Interface())
	default:
		return tableCell(fmt.Sprint(value.Interface()))
	}
}

// renderDecodedRows renders a decoded JSON array of objects with the union of
// the observed keys (first-object order) as columns.
func renderDecodedRows(cmd *cobra.Command, rows []any) error {
	headers := make([]string, 0, 8)
	seen := make(map[string]bool)
	for _, row := range rows {
		object, ok := row.(map[string]any)
		if !ok {
			continue
		}
		for key := range object {
			if !seen[key] {
				seen[key] = true
				headers = append(headers, key)
			}
		}
	}
	columns := make([]tableColumn[any], 0, len(headers))
	for _, header := range headers {
		key := header
		columns = append(columns, tableColumn[any]{header, func(row any) string {
			object, ok := row.(map[string]any)
			if !ok {
				return ""
			}
			value, present := object[key]
			if !present {
				return ""
			}
			switch typed := value.(type) {
			case string:
				return typed
			case nil:
				return ""
			default:
				return compactJSON(typed)
			}
		}})
	}
	return renderTableRows(cmd, rows, columns)
}

// renderKeyValueTable renders a decoded JSON object as a KEY/VALUE table.
func renderKeyValueTable(cmd *cobra.Command, content map[string]any) error {
	keys := make([]string, 0, len(content))
	for key := range content {
		keys = append(keys, key)
	}
	sortStrings(keys)
	return renderTableRows(cmd, keys, []tableColumn[string]{
		{"KEY", func(key string) string { return key }},
		{"VALUE", func(key string) string {
			switch typed := content[key].(type) {
			case string:
				return typed
			case nil:
				return ""
			default:
				return compactJSON(typed)
			}
		}},
	})
}

// sortStrings is a tiny insertion sort keeping table.go free of sort import
// order surprises; key counts here are small.
func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}
