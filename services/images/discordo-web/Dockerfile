# syntax=docker/dockerfile:1
# Multi-stage: compile discordo, source ttyd from the pinned upstream image, combine into one minimal runtime.

ARG DISCORDO_COMMIT=976d7584f1a9db706c4304eba0d2b1782ffc4450
ARG TTYD_VERSION=1.7.7

# Stage 1: compile discordo. no_voice drops the C-compiler/libpulse/libasound requirement (CGO_ENABLED=0 works).
FROM golang:1.27-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS discordo-build
ARG DISCORDO_COMMIT
WORKDIR /src
# git is needed only to fetch the pinned commit; discordo publishes no releases or tags.
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*
RUN git clone https://github.com/ayn2op/discordo.git . && git checkout --detach "${DISCORDO_COMMIT}"
RUN CGO_ENABLED=0 go build -tags no_voice -trimpath -ldflags="-s -w" -o /out/discordo .

# Stage 2: pinned upstream ttyd image, used only as a source for the ttyd binary.
FROM tsl0922/ttyd:1.7.7@sha256:9a058c087bca6df456cb728514eafe778ea384369a622b3604c8b5256b67237d AS ttyd-upstream

# Stage 3: minimal runtime combining both binaries.
FROM debian:12-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
ARG DISCORDO_COMMIT
ARG TTYD_VERSION
LABEL org.opencontainers.image.title="discordo-web" \
      org.opencontainers.image.description="ttyd web-terminal bridge to the discordo Discord TUI client" \
      org.opencontainers.image.source="https://github.com/jomakori/gke_GitOps" \
      org.opencontainers.image.revision="${DISCORDO_COMMIT}" \
      org.opencontainers.image.version="ttyd-${TTYD_VERSION}"
# tini reaps the discordo child process ttyd spawns as its session command.
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates tini && rm -rf /var/lib/apt/lists/*
COPY --from=discordo-build /out/discordo /usr/local/bin/discordo
COPY --from=ttyd-upstream /usr/bin/ttyd /usr/local/bin/ttyd
EXPOSE 7681
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["ttyd", "-W", "-p", "7681", "discordo"]
