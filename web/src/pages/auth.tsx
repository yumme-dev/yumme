import { useId, useState } from "react";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowLeft, ArrowRight, ArrowUpRight, Eye, EyeOff, Hammer, KeyRound, LoaderCircle, Rocket, UploadCloud } from "lucide-react";
import { z } from "zod";
import { DataForm, Notice, passwordSchema } from "../components/console-kit";
import { BrandLogo } from "../components/brand-logo";
import { ThemeToggle } from "../components/theme-toggle";
import { Button } from "../components/ui/button";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { errorMessage, platform } from "../lib/platform";
import { publicOIDCProvidersOptions, sessionOptions } from "../session";

export function AuthPage({ mode }: { mode: "login" | "reset" }) {
  const navigate = useNavigate();
  const client = useQueryClient();
  const search = useSearch({ strict: false }) as {
    token?: string;
    redirect?: string;
    return_request?: string;
    oidc_failed?: boolean;
  };
  const [completed, setCompleted] = useState(false);
  const initialToken = new URLSearchParams(window.location.hash.slice(1)).get("token") ?? search.token ?? "";
  const title = mode === "login" ? "登录 Yumme" : "设置 / 重置密码";

  return (
    // Website-style backdrop: full-bleed precision grid plus a top radial
    // glow. `isolate` keeps the -z-10 glow layers inside this subtree, and
    // the layers stay decorative (pointer-events-none) so the form is usable.
    <div className="bg-precision-grid relative isolate w-full">
      <div
        aria-hidden="true"
        className="hero-radial-glow pointer-events-none absolute inset-x-0 top-0 -z-10 h-80"
      />
      <div className="absolute right-4 top-4 z-10 sm:right-6">
        <ThemeToggle />
      </div>
      <main
        id="main-content"
        className="mx-auto grid min-h-dvh w-full max-w-6xl items-center gap-12 px-5 py-10 md:grid-cols-[1.05fr_420px] md:gap-16 lg:px-12"
      >
        <section className="self-start md:self-center">
          <Link
            to="/"
            className="group inline-flex items-center gap-2 rounded-md transition-colors hover:text-primary"
          >
            <BrandLogo size="md" />
          </Link>
          <div className="mt-10 hidden max-w-md md:block">
            <p className="mb-3 text-xs font-medium tracking-[0.14em] text-muted-foreground">你的应用，从这里开始</p>
            <h1 className="text-4xl font-semibold leading-[1.2] tracking-tight">
              专注应用。
              <br />
              让交付有条不紊。
            </h1>
            <p className="mt-5 max-w-sm text-sm leading-relaxed text-muted-foreground">
              统一管理工作空间、应用配置与访问权限。构建验证、发布上线与运行观测彼此独立，每一步直连真实控制面。
            </p>
            <div className="mt-8 flex items-center gap-3 rounded-lg border bg-card/80 px-4 py-3 text-xs text-muted-foreground">
              <span className="inline-flex items-center gap-1.5 font-medium text-foreground">
                <UploadCloud className="size-3.5 text-muted-foreground" aria-hidden="true" />
                源码
              </span>
              <ArrowRight className="size-3.5 shrink-0 text-border-strong" aria-hidden="true" />
              <span className="inline-flex items-center gap-1.5 font-medium text-foreground">
                <Hammer className="size-3.5 text-muted-foreground" aria-hidden="true" />
                构建
              </span>
              <ArrowRight className="size-3.5 shrink-0 text-border-strong" aria-hidden="true" />
              <span className="inline-flex items-center gap-1.5 font-medium text-foreground">
                <Rocket className="size-3.5 text-muted-foreground" aria-hidden="true" />
                部署与观测
              </span>
            </div>
            <div className="mt-10 border-t pt-4 text-xs tracking-wider text-muted-foreground">
              YUMME · APPLICATION CONSOLE
            </div>
          </div>
        </section>

        <section className="rounded-xl border bg-card p-6 shadow-xs sm:p-8">
          <h2 className="text-xl font-semibold tracking-tight">{title}</h2>
          <p className="mb-6 mt-1.5 text-sm text-muted-foreground">
            {mode === "login"
              ? "使用全局管理员或团队提供的本地账户。"
              : "首次激活或重置密码都使用管理员提供的一次性令牌，设置新密码后即可登录。"}
          </p>

          {mode === "login" && search.oidc_failed && (
            <div className="mb-4">
              <Notice tone="error">外部登录失败。请重新登录，或联系全局管理员检查账户绑定。</Notice>
            </div>
          )}

          {completed ? (
            <div className="space-y-4">
              <Notice tone="success">密码已保存。请使用新密码登录。</Notice>
              <Button asChild className="w-full">
                <Link to="/login">
                  前往登录
                  <ArrowUpRight className="size-4" />
                </Link>
              </Button>
            </div>
          ) : mode === "login" ? (
            <LoginForm
              onSuccess={async () => {
                await client.cancelQueries();
                client.clear();
                const session = await client.fetchQuery(sessionOptions);
                if (!session.user) throw new Error("登录完成但未建立会话，请检查浏览器 Cookie 设置。");
                if (search.return_request && /^req_[A-Za-z0-9_-]{20,100}$/.test(search.return_request)) {
                  await navigate({ to: "/authorize", search: { request_id: search.return_request } });
                } else {
                  const target =
                    search.redirect?.startsWith("/") &&
                    !search.redirect.startsWith("//") &&
                    !search.redirect.startsWith("/login")
                      ? search.redirect
                      : "/";
                  await navigate({ to: target });
                }
              }}
            />
          ) : (
            <DataForm
              key={mode}
              submitFullWidth
              submitLabel="设置新密码"
              fields={[
                {
                  name: "token",
                  label: "激活 / 重置令牌",
                  value: initialToken,
                  required: true,
                  schema: z.string().trim().min(1, "请填写管理员提供的一次性激活 / 重置令牌。"),
                  autoComplete: "off",
                },
                {
                  name: "password",
                  label: "新密码",
                  type: "password",
                  required: true,
                  schema: passwordSchema,
                  hint: "新密码必须为 12～128 个字节。",
                  autoComplete: "new-password",
                },
                {
                  name: "confirm",
                  label: "确认新密码",
                  type: "password",
                  required: true,
                  schema: z.string().min(1, "请再次输入新密码以确认。"),
                  autoComplete: "new-password",
                },
              ]}
              onSubmit={async (value) => {
                await platform.identity.completePasswordReset({ token: value.token, newPassword: value.password });
                setCompleted(true);
                await navigate({ to: "/reset-password", replace: true });
              }}
            />
          )}

          {mode === "login" && <OIDCProvidersSection returnRequest={search.return_request} redirect={search.redirect} />}

          {mode === "login" ? (
            <div className="mt-6 border-t pt-4 text-xs text-muted-foreground">
              没有账户或忘记密码？请联系全局管理员。
            </div>
          ) : (
            <Link
              className="mt-6 inline-flex items-center gap-1.5 text-sm text-muted-foreground transition-colors hover:text-foreground"
              to="/login"
            >
              <ArrowLeft className="size-4" />
              返回登录
            </Link>
          )}
        </section>
      </main>
    </div>
  );
}

// 已启用的 OIDC 身份源按钮：无会话即可读取；按提供方分别发起外部登录。
function OIDCProvidersSection({ returnRequest, redirect }: { returnRequest?: string; redirect?: string }) {
  const providers = useQuery(publicOIDCProvidersOptions);
  const [openingProvider, setOpeningProvider] = useState("");
  const [externalError, setExternalError] = useState("");
  if (!providers.data?.providers.length) return null;
  return (
    <div className="mt-5 space-y-3">
      <div className="relative flex items-center">
        <div className="h-px flex-1 bg-border" />
        <span className="px-3 text-xs text-muted-foreground">或</span>
        <div className="h-px flex-1 bg-border" />
      </div>
      {providers.data.providers.map((provider) => (
        <Button
          key={provider.name}
          variant="outline"
          className="w-full"
          disabled={openingProvider !== ""}
          onClick={async () => {
            setOpeningProvider(provider.name);
            setExternalError("");
            try {
              await platform.startExternalLogin({
                provider: provider.name,
                returnRequest,
                redirect,
              });
            } catch (error) {
              setExternalError(error instanceof Error ? error.message : "外部登录暂不可用，请重试。");
              setOpeningProvider("");
            }
          }}
        >
          <KeyRound className="size-4 text-muted-foreground" aria-hidden="true" />
          {openingProvider === provider.name ? "正在打开登录…" : `使用 ${provider.displayName || provider.name} 登录`}
        </Button>
      ))}
      {externalError && <Notice tone="error">{externalError}</Notice>}
    </div>
  );
}

function LoginForm({ onSuccess }: { onSuccess: () => Promise<void> }) {
  const id = useId();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [touched, setTouched] = useState<{ username?: boolean; password?: boolean }>({});
  const [showPassword, setShowPassword] = useState(false);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  const [challengeToken, setChallengeToken] = useState("");
  const [totpCode, setTotpCode] = useState("");
  const [totpTouched, setTotpTouched] = useState(false);

  const usernameError = touched.username && !username.trim() ? "请填写用户名。" : "";
  const passwordError = touched.password && !password ? "请填写密码。" : "";
  const trimmedCode = totpCode.trim();
  const totpError = totpTouched
    ? !trimmedCode
      ? "请输入验证器应用当前显示的 6 位数字验证码。"
      : !/^\d{6}$/.test(trimmedCode)
        ? "验证码必须为 6 位数字，请核对验证器应用后重新输入。"
        : ""
    : "";

  async function submit(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (pending) return;
    setTouched({ username: true, password: true });
    if (!username.trim() || !password) {
      const form = event.currentTarget;
      requestAnimationFrame(() => {
        form.querySelector<HTMLElement>('[aria-invalid="true"]')?.focus();
      });
      return;
    }
    setPending(true);
    setError("");
    try {
      const response = await platform.identity.login({ username: username.trim(), password });
      if (response.mfaRequired && response.challengeToken) {
        setChallengeToken(response.challengeToken);
        setTotpCode("");
        setTotpTouched(false);
        return;
      }
      await onSuccess();
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setPending(false);
    }
  }

  async function submitTotp(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (pending) return;
    setTotpTouched(true);
    if (!/^\d{6}$/.test(totpCode.trim())) {
      const form = event.currentTarget;
      requestAnimationFrame(() => {
        form.querySelector<HTMLElement>('[aria-invalid="true"]')?.focus();
      });
      return;
    }
    setPending(true);
    setError("");
    try {
      await platform.identity.verifyLoginTOTP({ challengeToken, code: totpCode.trim() });
      await onSuccess();
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setPending(false);
    }
  }

  if (challengeToken) {
    return (
      <form className="space-y-4" noValidate onSubmit={(event) => void submitTotp(event)}>
        <Notice tone="info">该账户已开启两步验证，请输入验证器应用生成的 6 位动态验证码完成登录。</Notice>
        <div className="space-y-1.5">
          <div className="flex items-center">
            <Label htmlFor={`${id}-totp`}>6 位动态验证码</Label>
            <span className="ml-0.5 text-destructive" aria-hidden="true">
              *
            </span>
          </div>
          <Input
            id={`${id}-totp`}
            name="totp"
            inputMode="numeric"
            autoComplete="one-time-code"
            placeholder="123456"
            value={totpCode}
            autoFocus
            aria-required="true"
            aria-invalid={!!totpError}
            aria-describedby={totpError ? `${id}-totp-error` : undefined}
            onBlur={() => setTotpTouched(true)}
            onChange={(event) => {
              setTotpCode(event.target.value.replace(/[^\d]/g, "").slice(0, 6));
              if (error) setError("");
            }}
            disabled={pending}
            className="font-mono tracking-[0.4em]"
          />
          {totpError && (
            <p id={`${id}-totp-error`} role="alert" className="text-xs leading-relaxed text-destructive">
              {totpError}
            </p>
          )}
        </div>
        <p className="text-xs leading-relaxed text-muted-foreground">
          若验证器设备丢失无法获取验证码，请联系全局管理员在平台中重置两步验证；运维人员也可在服务器执行{" "}
          <code className="inline-code">yumme-server admin reset-totp</code> 进行重置。
        </p>
        {error && <Notice tone="error">{error}</Notice>}
        <Button type="submit" disabled={pending} className="w-full">
          {pending ? (
            <>
              <LoaderCircle className="animate-spin" />
              正在验证…
            </>
          ) : (
            "验证并登录"
          )}
        </Button>
        <Button
          type="button"
          variant="outline"
          disabled={pending}
          className="w-full"
          onClick={() => {
            setChallengeToken("");
            setTotpCode("");
            setTotpTouched(false);
            setError("");
          }}
        >
          <ArrowLeft className="size-4" />
          返回登录
        </Button>
      </form>
    );
  }

  return (
    <form className="space-y-4" noValidate onSubmit={(event) => void submit(event)}>
      <div className="space-y-1.5">
        <div className="flex items-center">
          <Label htmlFor={`${id}-username`}>用户名</Label>
          <span className="ml-0.5 text-destructive" aria-hidden="true">
            *
          </span>
        </div>
        <Input
          id={`${id}-username`}
          name="username"
          value={username}
          placeholder="输入用户名"
          autoFocus
          aria-required="true"
          aria-invalid={!!usernameError}
          aria-describedby={usernameError ? `${id}-username-error` : undefined}
          onBlur={() => setTouched((prev) => ({ ...prev, username: true }))}
          onChange={(event) => {
            setUsername(event.target.value);
            if (error) setError("");
          }}
          autoComplete="username"
          disabled={pending}
        />
        {usernameError && (
          <p id={`${id}-username-error`} role="alert" className="text-xs leading-relaxed text-destructive">
            {usernameError}
          </p>
        )}
      </div>
      <div className="space-y-1.5">
        <div className="flex items-center">
          <Label htmlFor={`${id}-password`}>密码</Label>
          <span className="ml-0.5 text-destructive" aria-hidden="true">
            *
          </span>
        </div>
        <div className="relative">
          <Input
            id={`${id}-password`}
            name="password"
            type={showPassword ? "text" : "password"}
            value={password}
            placeholder="输入密码"
            aria-required="true"
            aria-invalid={!!passwordError}
            aria-describedby={passwordError ? `${id}-password-error` : undefined}
            onBlur={() => setTouched((prev) => ({ ...prev, password: true }))}
            onChange={(event) => {
              setPassword(event.target.value);
              if (error) setError("");
            }}
            autoComplete="current-password"
            disabled={pending}
            className="pr-9"
          />
          <button
            type="button"
            aria-label={showPassword ? "隐藏密码" : "显示密码"}
            onClick={() => setShowPassword((prev) => !prev)}
            className="absolute right-2 top-1/2 -translate-y-1/2 rounded p-1 text-muted-foreground transition-colors hover:text-foreground"
          >
            {showPassword ? <EyeOff className="size-4" /> : <Eye className="size-4" />}
          </button>
        </div>
        {passwordError && (
          <p id={`${id}-password-error`} role="alert" className="text-xs leading-relaxed text-destructive">
            {passwordError}
          </p>
        )}
      </div>
      {error && <Notice tone="error">{error}</Notice>}
      <Button type="submit" disabled={pending} className="w-full">
        {pending ? (
          <>
            <LoaderCircle className="animate-spin" />
            正在登录…
          </>
        ) : (
          "登录"
        )}
      </Button>
    </form>
  );
}
