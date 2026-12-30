// Package inventory manages instance execution resources and runtime-editable
// instance settings; it never spawns resident processes.
package inventory

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

type Service struct {
	db     *gorm.DB
	access *authorization.Access
	box    *security.SecretBox
	// netPolicy is the control-plane outbound guard wired once at assembly
	// (EnableNetguard); registry probes fall back to the safe public-HTTPS
	// default while it is unset. It is read-only after wiring.
	netPolicy *netguard.Policy
}

func NewService(db *gorm.DB, access *authorization.Access, box *security.SecretBox) *Service {
	return &Service{db: db, access: access, box: box}
}

// EnableNetguard injects the maintainer-configured outbound policy used by
// registry probes. Assembly-only: call once during process startup, never
// while requests are in flight.
func (s *Service) EnableNetguard(policy *netguard.Policy) {
	if policy != nil {
		s.netPolicy = policy
	}
}

func invalid(message string) error { return fmt.Errorf("%w: %s", authorization.ErrInvalid, message) }
func missing(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return authorization.ErrNotFound
	}
	return err
}
func conflicting(err error) error {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) && pgError.Code == "23505" {
		return authorization.ErrConflict
	}
	return err
}
func validateName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) < 1 || utf8.RuneCountInString(name) > 100 {
		return "", invalid("名称需要1～100字符")
	}
	return name, nil
}
func validateCluster(input ClusterInput) (ClusterInput, error) {
	name, err := validateName(input.Name)
	input.Name = name
	if err != nil {
		return input, err
	}
	// An omitted mode defaults to AUTO so existing callers that only pass
	// Capacity keep their previous behavior; anything else must be a valid
	// mode name.
	if input.ConcurrencyMode == "" {
		input.ConcurrencyMode = buildconcurrency.ModeAuto
	}
	if !buildconcurrency.ValidConcurrencyMode(input.ConcurrencyMode) {
		return input, invalid("并发模式无效")
	}
	if !naming.ValidWorkerID(input.WorkerID) || input.Capacity < 1 || input.Capacity > 1000 {
		return input, invalid("worker身份或容量无效")
	}
	return input, nil
}

var prefixPattern = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)*$`)

func validatePrefix(value string) error {
	if len(value) > 200 || value != strings.TrimSpace(value) || (value != "" && !prefixPattern.MatchString(value)) {
		return invalid("仓库前缀必须是规范小写repository路径")
	}
	return nil
}
func registryURL(value string) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") || parsed.RawPath != "" || parsed.Opaque != "" {
		return "", invalid("仓库地址必须为HTTPS根地址，不能含凭据、查询或路径")
	}
	return "https://" + strings.ToLower(parsed.Host), nil
}
func validateRegistry(input RegistryInput) (RegistryInput, error) {
	var err error
	input.Name, err = validateName(input.Name)
	if err != nil {
		return input, err
	}
	input.URL, err = registryURL(input.URL)
	if err != nil {
		return input, err
	}
	if err := validatePrefix(input.RepositoryPrefix); err != nil {
		return input, err
	}
	if len(input.Username) > 256 || len(input.Password) > 65536 || !utf8.ValidString(input.Username) {
		return input, invalid("仓库凭据长度无效")
	}
	input.Provider, _, err = normalizeRegistryProvider(input.Provider)
	if err != nil {
		return input, err
	}
	input.CacheMode, err = normalizeRegistryCacheMode(input.CacheMode)
	if err != nil {
		return input, err
	}
	return input, nil
}

// registryCredentialIdentity binds registry password ciphertext to the
// registry resource identity so ciphertext cannot be swapped between rows.
func registryCredentialIdentity(registryID string) string {
	return "registry/" + registryID + "/password"
}
