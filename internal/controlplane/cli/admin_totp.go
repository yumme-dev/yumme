package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"gorm.io/gorm"
)

// AdminResetTOTPInput describes the maintainer break-glass reset of one
// account's TOTP credential. It runs on the host that can reach the control
// plane database and requires no browser session or master key: deleting the
// credential row never reads the encrypted secret.
type AdminResetTOTPInput struct {
	DatabaseURL string
	Username    string
}

// RunAdminResetTOTP removes the named account's TOTP credential and bumps its
// auth_version through the real identity domain service, so a sole locked-out
// administrator can regain access from the local machine. The reset is always
// recorded as a system audit event (empty actor).
func RunAdminResetTOTP(ctx context.Context, in AdminResetTOTPInput) (identity.UserView, error) {
	if strings.TrimSpace(in.Username) == "" {
		return identity.UserView{}, errors.New("缺少要重置的账号用户名（--username）")
	}
	db, err := store.Open(ctx, in.DatabaseURL)
	if err != nil {
		return identity.UserView{}, err
	}
	defer store.Close(db)
	return runAdminResetTOTPWithDB(ctx, db, in)
}

func runAdminResetTOTPWithDB(ctx context.Context, db *gorm.DB, in AdminResetTOTPInput) (identity.UserView, error) {
	if strings.TrimSpace(in.Username) == "" {
		return identity.UserView{}, errors.New("缺少要重置的账号用户名（--username）")
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		return identity.UserView{}, err
	}
	service, err := identity.NewService(db, access)
	if err != nil {
		return identity.UserView{}, err
	}
	return service.AdminResetTOTP(ctx, in.Username)
}

// NewAdminResetTOTPCommand builds the `admin reset-totp` cobra command. It
// reads --database-url / DATABASE_URL through viper with the same precedence
// as bootstrap-cluster; root.go wiring arrives with the control-plane wave.
func NewAdminResetTOTPCommand() *cobra.Command {
	var in AdminResetTOTPInput
	config := viper.New()
	config.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	config.AutomaticEnv()
	cmd := &cobra.Command{
		Use:   "reset-totp",
		Short: "维护员熔断重置：删除指定账号的两步验证凭据并使其全部会话失效",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in.DatabaseURL = config.GetString("database-url")
			if in.DatabaseURL == "" {
				in.DatabaseURL = os.Getenv("DATABASE_URL")
			}
			user, err := RunAdminResetTOTP(cmd.Context(), in)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(user)
		},
	}
	cmd.Flags().StringVar(&in.Username, "username", "", "要重置两步验证的账号用户名")
	_ = cmd.MarkFlagRequired("username")
	cmd.Flags().String("database-url", config.GetString("database-url"), "PostgreSQL 连接地址（缺省读取 DATABASE_URL 环境变量）")
	_ = config.BindPFlag("database-url", cmd.Flags().Lookup("database-url"))
	return cmd
}
