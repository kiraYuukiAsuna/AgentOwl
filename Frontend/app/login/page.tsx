"use client";
import { Suspense } from "react";
import { useSearchParams } from "next/navigation";
import { ArrowRight } from "lucide-react";
import useSWR from "swr";
import { safeReturnPath } from "@/lib/access";
import { api } from "@/lib/api/client";
import { OwlMark } from "@/components/app-shell";
import { Button } from "@/components/ui/button";
import { ErrorState, Loading } from "@/components/common";

export default function LoginPage() {
  return (
    <Suspense fallback={<Loading />}>
      <LoginForm />
    </Suspense>
  );
}

function larkLoginUrl(connectorId: string, nextPath: string) {
  const params = new URLSearchParams({ connector_id: connectorId });
  if (nextPath && nextPath !== "/") params.set("next", nextPath);
  return `/auth/lark/login?${params.toString()}`;
}

function LoginForm() {
  const query = useSearchParams();
  const nextPath = safeReturnPath(query.get("next"));
  const {
    data: config,
    error: configError,
    isLoading,
    mutate: refreshConfig,
  } = useSWR("auth-config", api.authConfig, { shouldRetryOnError: false });
  const larkApps = config?.larkApps ?? [];

  return (
    <main className="flex min-h-dvh items-center justify-center px-5 py-10">
      <div className="w-full max-w-md">
        <div className="mb-7 flex items-center gap-3">
          <OwlMark className="size-9 text-primary" />
          <span className="text-base font-semibold">AgentOwl</span>
        </div>
        <section className="rounded-xl border border-border bg-card p-6 shadow-[0_12px_40px_-24px_rgb(15_23_42/0.25)] sm:p-8">
          <h1 className="text-2xl font-semibold tracking-tight">登录</h1>
          {query.get("login_error") && (
            <p
              role="alert"
              className="mt-4 rounded-lg bg-red-50 p-3 text-xs leading-relaxed text-red-700"
            >
              {query.get("login_error")}
            </p>
          )}
          {isLoading ? (
            <Loading text="正在加载登录方式…" />
          ) : configError ? (
            <ErrorState
              error={configError}
              retry={() => void refreshConfig()}
            />
          ) : larkApps.length > 0 ? (
            <div className="mt-6 space-y-3">
              <p className="text-xs leading-6 text-muted-foreground">
                使用飞书 OAuth 授权登录，首次登录将自动开通只读访问权限。
              </p>
              <div className="space-y-2.5 pt-1">
                {larkApps.map((app, index) => (
                  <Button
                    key={app.id}
                    variant={index === 0 ? "default" : "outline"}
                    className="w-full"
                    size="lg"
                    asChild
                  >
                    <a href={larkLoginUrl(app.id ?? "", nextPath)}>
                      {app.provider === "lark" ? "使用 Lark 登录" : "使用飞书登录"}
                      {larkApps.length > 1 && (
                        <span className="text-xs opacity-75">{app.name}</span>
                      )}
                      <ArrowRight className="size-4" />
                    </a>
                  </Button>
                ))}
              </div>
            </div>
          ) : (
            <p
              role="alert"
              className="mt-6 rounded-lg border border-amber-200 bg-amber-50 p-3.5 text-xs leading-6 text-amber-900"
            >
              尚未启用支持 OAuth 登录的飞书 / Lark 应用，请联系管理员在「平台账号」中开启飞书登录。
            </p>
          )}
          <p className="mt-6 text-center text-xs leading-6 text-muted-foreground">
            遇到登录问题？请联系团队管理员。
          </p>
        </section>
      </div>
    </main>
  );
}
