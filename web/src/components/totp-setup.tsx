import { useRef, useState } from "react";
import { KeyRound, ShieldCheck } from "lucide-react";
import { toast } from "sonner";
import { Notice } from "./console-kit";
import { CopyIconButton } from "./copyable-value";
import { QrCodeSvg } from "./qr-code";
import { Badge } from "./ui/badge";
import { Button } from "./ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "./ui/dialog";
import { Input } from "./ui/input";
import { Label } from "./ui/label";
import { errorMessage, formatTime, platform } from "../lib/platform";

function validateCode(value: string): string {
  const trimmed = value.trim();
  if (!trimmed) return "请输入验证器应用当前显示的 6 位数字验证码。";
  if (!/^\d{6}$/.test(trimmed)) return "验证码必须为 6 位数字，请核对验证器应用后重新输入。";
  return "";
}

function validatePassword(value: string): string {
  const trimmed = value.trim();
  if (!trimmed) return "请输入当前登录密码，用于确认关闭两步验证。";
  return "";
}

type SetupDraft = {
  secret: string;
  otpauthUrl: string;
  expiresAt: string;
};

export function TotpSetupCard({
  enabled,
  username,
  onChanged,
}: {
  enabled: boolean;
  username: string;
  onChanged?: () => void;
}) {
  const [setup, setSetup] = useState<SetupDraft | null>(null);
  const [code, setCode] = useState("");
  const [codeTouched, setCodeTouched] = useState(false);
  const [beginPending, setBeginPending] = useState(false);
  const [confirmPending, setConfirmPending] = useState(false);
  const [setupError, setSetupError] = useState("");
  const [disableOpen, setDisableOpen] = useState(false);
  const [password, setPassword] = useState("");
  const [passwordTouched, setPasswordTouched] = useState(false);
  const [disablePending, setDisablePending] = useState(false);
  const [disableError, setDisableError] = useState("");
  const codeInputRef = useRef<HTMLInputElement>(null);
  const disableFormRef = useRef<HTMLFormElement>(null);

  const codeError = codeTouched ? validateCode(code) : "";
  const passwordError = passwordTouched ? validatePassword(password) : "";

  const beginSetup = async () => {
    setSetupError("");
    setBeginPending(true);
    try {
      const response = await platform.identity.beginTOTPSetup({});
      setCode("");
      setCodeTouched(false);
      setSetup({ secret: response.secret, otpauthUrl: response.otpauthUrl, expiresAt: response.expiresAt });
    } catch (reason) {
      setSetupError(errorMessage(reason));
    } finally {
      setBeginPending(false);
    }
  };

  const confirmSetup = async () => {
    setSetupError("");
    setCodeTouched(true);
    const error = validateCode(code);
    if (error) {
      codeInputRef.current?.focus();
      return;
    }
    setConfirmPending(true);
    try {
      await platform.identity.confirmTOTPSetup({ code: code.trim() });
      toast.success("两步验证已开启，下次登录需要输入验证码。");
      setSetup(null);
      setCode("");
      setCodeTouched(false);
      onChanged?.();
    } catch (reason) {
      setSetupError(errorMessage(reason));
    } finally {
      setConfirmPending(false);
    }
  };

  const disableTotp = async () => {
    setDisableError("");
    setPasswordTouched(true);
    const error = validatePassword(password);
    if (error) {
      disableFormRef.current?.querySelector<HTMLElement>('[aria-invalid="true"]')?.focus();
      return;
    }
    setDisablePending(true);
    try {
      await platform.identity.disableTOTP({ password: password });
      toast.success("两步验证已关闭。");
      setDisableOpen(false);
      setPassword("");
      setPasswordTouched(false);
      onChanged?.();
    } catch (reason) {
      setDisableError(errorMessage(reason));
    } finally {
      setDisablePending(false);
    }
  };

  return (
    <section aria-label="两步验证" className="space-y-4 rounded-lg border bg-card p-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex items-start gap-3">
          <div className="flex size-10 items-center justify-center rounded-lg border bg-surface-subtle text-muted-foreground">
            <ShieldCheck className="size-5" aria-hidden="true" />
          </div>
          <div className="space-y-1">
            <div className="flex flex-wrap items-center gap-2">
              <h2 className="text-base font-semibold">两步验证（TOTP）</h2>
              {enabled ? (
                <Badge variant="success">已开启两步验证</Badge>
              ) : (
                <Badge variant="secondary">未开启</Badge>
              )}
            </div>
            <p className="text-sm leading-relaxed text-muted-foreground">
              为账户「{username}」绑定验证器应用（如 1Password、Google Authenticator），登录时除密码外还需输入 6 位动态验证码。
            </p>
          </div>
        </div>
      </div>

      {enabled ? (
        <div className="space-y-3">
          <p className="text-sm leading-relaxed text-muted-foreground">
            关闭两步验证后，登录仅凭密码即可完成，账户安全性会明显下降。如验证器丢失且无法登录，
            可由全局管理员在「全局管理 → 用户」中重置该用户的两步验证；运维人员也可在服务器执行
            <code className="inline-code">yumme-server admin reset-totp</code>作为兜底恢复手段。
          </p>
          <Button type="button" variant="destructive" onClick={() => setDisableOpen(true)}>
            关闭两步验证
          </Button>
        </div>
      ) : setup ? (
        <div className="grid gap-5 md:grid-cols-[auto_minmax(0,1fr)] md:items-start">
          <div className="flex flex-col items-center gap-2 md:items-start">
            <QrCodeSvg value={setup.otpauthUrl} label="两步验证二维码" />
            <p className="text-center text-xs text-muted-foreground md:w-full md:text-center">浏览器本地离线生成</p>
          </div>
          <div className="min-w-0 space-y-4">
            <p className="text-xs leading-relaxed text-muted-foreground">
              使用验证器应用直接扫描二维码（窄屏位于上方，宽屏位于左侧），或手动复制下方 Base32 密钥 / otpauth:// 链接导入。
              二维码在浏览器本地生成，密钥不会发送给第三方服务。
              {setup.expiresAt && ` 该绑定密钥将于 ${formatTime(setup.expiresAt)} 过期，过期后请重新生成。`}
            </p>
            <div className="space-y-1.5">
              <Label htmlFor="totp-secret">密钥（Base32）</Label>
              <div className="flex min-w-0 items-center justify-between gap-2 rounded-md border bg-surface-subtle/60 px-3 py-2">
                <code id="totp-secret" className="min-w-0 flex-1 select-all break-all font-mono text-[13px] tracking-wider text-foreground">
                  {setup.secret}
                </code>
                <CopyIconButton value={setup.secret} label="密钥" />
              </div>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="totp-otpauth">otpauth 绑定链接</Label>
              <div className="flex min-w-0 items-start justify-between gap-2 rounded-md border bg-surface-subtle/60 px-3 py-2">
                <code id="totp-otpauth" className="min-w-0 flex-1 select-all break-all font-mono text-xs leading-relaxed text-muted-foreground">
                  {setup.otpauthUrl}
                </code>
                <CopyIconButton value={setup.otpauthUrl} label="otpauth 链接" />
              </div>
            </div>
            <div className="space-y-1.5">
              <div className="flex items-center">
                <Label htmlFor="totp-code">验证码</Label>
                <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
              </div>
              <Input
                ref={codeInputRef}
                id="totp-code"
                inputMode="numeric"
                autoComplete="one-time-code"
                className="max-w-40 font-mono tracking-[0.4em]"
                value={code}
                placeholder="123456"
                aria-invalid={codeError ? true : undefined}
                aria-describedby={codeError ? "totp-code-error" : undefined}
                onChange={(event) => {
                  setCode(event.target.value.replace(/[^\d]/g, "").slice(0, 6));
                  if (codeTouched) setCodeTouched(true);
                }}
                onBlur={() => setCodeTouched(true)}
              />
              {codeError && (
                <div id="totp-code-error" role="alert" className="text-xs leading-relaxed text-destructive">{codeError}</div>
              )}
            </div>
            {setupError && <Notice tone="error">{setupError}</Notice>}
            <div className="flex flex-wrap gap-2">
              <Button type="button" disabled={confirmPending} onClick={() => void confirmSetup()}>
                <KeyRound aria-hidden="true" />
                确认开启
              </Button>
              <Button
                type="button"
                variant="ghost"
                disabled={beginPending || confirmPending}
                onClick={() => {
                  setSetup(null);
                  setCode("");
                  setCodeTouched(false);
                  setSetupError("");
                }}
              >
                取消
              </Button>
              <Button type="button" variant="outline" disabled={beginPending || confirmPending} onClick={() => void beginSetup()}>
                重新生成密钥
              </Button>
            </div>
          </div>
        </div>
      ) : (
        <div className="space-y-3">
          <p className="text-sm leading-relaxed text-muted-foreground">
            开启后，登录需要输入验证器应用生成的 6 位动态验证码，可有效降低密码泄露带来的风险。
          </p>
          {setupError && <Notice tone="error">{setupError}</Notice>}
          <Button type="button" disabled={beginPending} onClick={() => void beginSetup()}>
            开启两步验证
          </Button>
        </div>
      )}

      <Dialog
        open={disableOpen}
        onOpenChange={(next) => {
          if (!disablePending) {
            setDisableOpen(next);
            if (!next) {
              setPassword("");
              setPasswordTouched(false);
              setDisableError("");
            }
          }
        }}
      >
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>关闭两步验证</DialogTitle>
            <DialogDescription>关闭后登录仅凭密码即可完成，请确认您了解相关风险。</DialogDescription>
          </DialogHeader>
          <form
            ref={disableFormRef}
            className="space-y-4"
            noValidate
            onSubmit={(event) => {
              event.preventDefault();
              void disableTotp();
            }}
          >
            <div className="space-y-1.5">
              <div className="flex items-center">
                <Label htmlFor="totp-disable-password">当前密码</Label>
                <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
              </div>
              <Input
                id="totp-disable-password"
                type="password"
                autoComplete="current-password"
                value={password}
                aria-invalid={passwordError ? true : undefined}
                aria-describedby={passwordError ? "totp-disable-password-error" : undefined}
                onChange={(event) => {
                  setPassword(event.target.value);
                  if (passwordTouched) setPasswordTouched(true);
                }}
                onBlur={() => setPasswordTouched(true)}
              />
              {passwordError && (
                <div id="totp-disable-password-error" role="alert" className="text-xs leading-relaxed text-destructive">{passwordError}</div>
              )}
            </div>
            {disableError && <Notice tone="error">{disableError}</Notice>}
            <DialogFooter>
              <Button type="button" variant="ghost" disabled={disablePending} onClick={() => setDisableOpen(false)}>
                取消
              </Button>
              <Button type="submit" variant="destructive" disabled={disablePending}>
                确认关闭
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </section>
  );
}
