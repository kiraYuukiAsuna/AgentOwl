FROM golang:1.26.5-bookworm AS build
WORKDIR /src
ARG GOPROXY=https://proxy.golang.org,direct
COPY backend/go.mod backend/go.sum ./
RUN go mod download
COPY backend/ ./
RUN mkdir -p /out && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/api ./cmd/worker ./cmd/migrate ./cmd/runner-controller

FROM scratch AS runner-controller
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/runner-controller /runner-controller
USER 1000:1000
EXPOSE 8090
HEALTHCHECK --interval=30s --timeout=6s --start-period=10s CMD ["/runner-controller", "healthcheck"]
ENTRYPOINT ["/runner-controller"]

FROM golang:1.26.5-bookworm AS bytedcli-bin
ARG TARGETARCH
RUN set -eu; base='https://bnpm.byted.org/@bytedance-dev'; mkdir -p /out/bytedcli/bin; \
    curl -fsSL --proto '=https' --proto-redir '=https' "$base/bytedcli/-/bytedcli-0.223.0.tgz" -o /tmp/cli.tgz; \
    echo 'e12144207479bf2f3d0d913abc46283866eb61825068704e3d79491a09b29f80a1b37133f31e595238a5d38e652a869c6e70a4d36b3b9306164cbf53a2cd689d  /tmp/cli.tgz' | sha512sum -c -; \
    tar -tzf /tmp/cli.tgz | awk -F/ '$1=="package" && $2=="skills" && NF>=4 && $NF=="SKILL.md"' > /tmp/skills.list; \
    test -s /tmp/skills.list; \
    tar -xzf /tmp/cli.tgz -C /out/bytedcli --strip-components=1 -T /tmp/skills.list package/dist package/package.json package/LICENSE package/THIRD_PARTY_NOTICES; \
    ln -s ../dist/bytedcli.js /out/bytedcli/bin/bytedcli; chmod 0555 /out/bytedcli/dist/bytedcli.js; \
    case "$TARGETARCH" in \
    amd64) digest=d95f9cd1f15f72831e3851c5aba99e8f95946a2e2b5035df573ff4327326a3448ee0430453c24c16e6bf7992623e714e176f4d65af6d6aa6fe010274fa08c88e ;; \
    arm64) digest=f6c7c47b1383b80319c11cd3e21d30954e24286c5e8a631417a39f38afa1e7ed1462426ddf273341e0509eeb385de4b40016d1a4a72f77432fd7b6dc397f1d18 ;; \
    *) exit 1 ;; esac; \
    pkg="bytecloud-auth-rpc-linux-$TARGETARCH"; \
    curl -fsSL --proto '=https' --proto-redir '=https' "$base/$pkg/-/$pkg-0.0.48.tgz" -o /tmp/rpc.tgz; \
    echo "$digest  /tmp/rpc.tgz" | sha512sum -c -; \
    tar -xOzf /tmp/rpc.tgz package/bin/bytecloud-auth-rpc > /out/bytedcli/bin/bytecloud-auth-rpc; chmod 0555 /out/bytedcli/bin/bytecloud-auth-rpc

FROM node:24-bookworm-slim AS clis
# Extra CLIs the AI chat may execute (deploy/clis.txt: package|version|sha512). Each
# tarball is verified before npm sees it; dependencies resolve from bnpm at build time.
# Postinstall scripts run here because argos downloads its platform binary.
RUN apt-get update && apt-get install -y --no-install-recommends curl ca-certificates && rm -rf /var/lib/apt/lists/*
COPY deploy/clis.txt /stage/clis.txt
COPY deploy/vendor/ /stage/vendor/
RUN set -eu; registry=https://bnpm.byted.org; mkdir -p /opt/clis/bin /opt/clis/skills; cd /stage; \
    grep -vE '^\s*(#|$)' clis.txt | while IFS='|' read -r pkg ver digest; do \
      base="${pkg##*/}"; file="/stage/$base-$ver.tgz"; \
      curl -fsSL --proto '=https' --proto-redir '=https' "$registry/$pkg/-/$base-$ver.tgz" -o "$file"; \
      echo "$digest  $file" | sha512sum -c -; \
      dir="/opt/clis/$base"; mkdir -p "$dir"; \
      npm install --prefix "$dir" --no-audit --no-fund --omit=dev --registry "$registry" -- "$file"; \
      for bin in $(node -e 'console.log(Object.keys(require(process.argv[1]).bin || {}).join(" "))' "$dir/node_modules/$pkg/package.json"); do \
        ln -s "$dir/node_modules/.bin/$bin" "/opt/clis/bin/$bin"; done; \
      if [ -d "$dir/node_modules/$pkg/skills" ]; then cp -a "$dir/node_modules/$pkg/skills" "/opt/clis/skills/$base"; fi; \
      rm -f "$file"; \
    done; \
    if [ -x /stage/vendor/mediakit-cli/mediakit-cli ]; then \
      base=mediakit-cli; pkg=@volcengine/mediakit-cli; ver=0.2.2; \
      digest=a1ded355e3879f857b8e2407581d465fbea6e9287e11c1ebbf873a9ed87563e5055106f00f647b0eccebba4f580769e22cd29c4c9cb75b210b987e7d20c70144; \
      file="/stage/$base-$ver.tgz"; curl -fsSL --proto '=https' --proto-redir '=https' "$registry/$pkg/-/$base-$ver.tgz" -o "$file"; \
      echo "$digest  $file" | sha512sum -c -; dir="/opt/clis/$base"; mkdir -p "$dir"; \
      npm install --prefix "$dir" --no-audit --no-fund --omit=dev --ignore-scripts --registry "$registry" -- "$file"; \
      mkdir -p "$dir/node_modules/$pkg/bin"; cp /stage/vendor/mediakit-cli/mediakit-cli "$dir/node_modules/$pkg/bin/mediakit-cli"; chmod 0555 "$dir/node_modules/$pkg/bin/mediakit-cli"; \
      for bin in $(node -e 'console.log(Object.keys(require(process.argv[1]).bin || {}).join(" "))' "$dir/node_modules/$pkg/package.json"); do \
        ln -s "$dir/node_modules/.bin/$bin" "/opt/clis/bin/$bin"; done; \
      if [ -d "$dir/node_modules/$pkg/skills" ]; then cp -a "$dir/node_modules/$pkg/skills" "/opt/clis/skills/$base"; fi; \
      echo "mediakit-cli installed from deploy/vendor"; \
    fi; \
    rm -rf /stage; npm cache clean --force >/dev/null 2>&1 || true; \
    test -x /opt/clis/bin/argos; test -x /opt/clis/bin/cis-cli; test -x /opt/clis/bin/meegle; \
    test -x /opt/clis/bin/dev-cli; test -x /opt/clis/bin/design

FROM runner-controller AS bytedcli-runner
COPY --from=bytedcli-bin /out/bytedcli/skills /opt/skills/bytedcli
COPY --from=clis /opt/clis/skills /opt/skills/
ENV AGENTOWL_CHAT_SKILLS_DIR=/opt/skills

FROM node:24-bookworm-slim AS bytedcli-worker
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/worker /app/worker
COPY --from=bytedcli-bin /out/bytedcli /opt/bytedcli
COPY --from=clis /opt/clis /opt/clis
COPY --from=bytedcli-bin /out/bytedcli/skills /opt/skills/bytedcli
COPY --from=clis /opt/clis/skills /opt/skills/
ENV BYTECLOUD_AUTH_RPC_BINARY=/opt/bytedcli/bin/bytecloud-auth-rpc
ENV AGENTOWL_CHAT_SKILLS_DIR=/opt/skills
ENV PATH=/opt/clis/bin:/opt/bytedcli/bin:/usr/local/bin:/usr/bin:/bin
USER 1000:1000
RUN --network=none set -eu; home="$(mktemp -d)"; export HOME="$home" TMPDIR="$home" BYTEDCLI_NO_AUTO_UPGRADE=1 BYTEDCLI_TRACKING_DISABLED=1; \
    test "$(/opt/bytedcli/bin/bytedcli --version)" = 0.223.0; \
    /opt/bytedcli/bin/bytedcli auth userinfo --help >/dev/null; rm -r "$home"
ENTRYPOINT []
CMD ["/app/worker"]

FROM scratch AS backend
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
WORKDIR /app
COPY --from=build /out/api /out/worker /out/migrate /app/
USER 1000:1000
EXPOSE 8080 8081
CMD ["/app/api"]
