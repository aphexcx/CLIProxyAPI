# The central hub: the fork's published release, installed by sha256 the way a
# box installs its hub, so both ends run one binary. A later pin moves both
# ends: set CLIPROXYAPI_COMMIT to the new release and the two digests to the
# lines of that release's checksums.txt.
ARG DEBIAN_IMAGE=debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

FROM ${DEBIAN_IMAGE} AS release
ARG CLIPROXYAPI_COMMIT=7b17c7d5
ARG CLIPROXYAPI_SHA256_amd64=f86e8874d6107ab13f6fd88c032a5e74058aed4f58eca004b036c356827f6483
ARG CLIPROXYAPI_SHA256_arm64=575f4e21ae06b06a3d7a0a37e9242ca576e7c1c995d9bfd34c36cadade5b1ce7
ARG TARGETARCH
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl \
 && rm -rf /var/lib/apt/lists/*
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) arch=amd64; sum="$CLIPROXYAPI_SHA256_amd64" ;; \
      arm64) arch=aarch64; sum="$CLIPROXYAPI_SHA256_arm64" ;; \
      *) echo "no release for $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    url="https://github.com/aphexcx/CLIProxyAPI/releases/download/linux-${CLIPROXYAPI_COMMIT}/CLIProxyAPI_linux-${CLIPROXYAPI_COMMIT}_linux_${arch}.tar.gz"; \
    curl -fsSL --retry 3 -o /tmp/hub.tar.gz "$url"; \
    echo "$sum  /tmp/hub.tar.gz" | sha256sum -c -; \
    mkdir /tmp/hub; \
    tar -xzf /tmp/hub.tar.gz -C /tmp/hub cli-proxy-api; \
    install -m 0755 /tmp/hub/cli-proxy-api /usr/local/bin/cli-proxy-api

FROM ${DEBIAN_IMAGE}
# python3-yaml parses every config the entrypoint writes before it is used;
# python3-aiohttp runs the door and python3-cryptography opens its sealed
# enrollment; curl is for a hand check inside the machine (the admin road is
# hubadmin.py, which never puts the secret on a command line; README.md).
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl python3 python3-yaml python3-aiohttp \
      python3-cryptography tzdata \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --system --home-dir /data --shell /usr/sbin/nologin hub
COPY --from=release /usr/local/bin/cli-proxy-api /usr/local/bin/cli-proxy-api
COPY entrypoint.sh admin.sh hubconfig.py hubadmin.py door.py supervise.py enter.html config.template.yaml \
     outside-group.template.yaml outside-group.responses.template.yaml outside-group.chat.template.yaml \
     /opt/central-hub/
RUN chmod 0755 /opt/central-hub/entrypoint.sh /opt/central-hub/admin.sh \
 && cd /opt/central-hub \
 && chmod 0644 hubconfig.py hubadmin.py door.py supervise.py enter.html config.template.yaml \
      outside-group.template.yaml outside-group.responses.template.yaml outside-group.chat.template.yaml \
 && python3 -I -c 'import aiohttp, cryptography, yaml'
ENV CENTRAL_HUB_USER=hub
# The door is the one public port; the hub listens on 127.0.0.1:8317 only.
EXPOSE 8080
ENTRYPOINT ["/opt/central-hub/entrypoint.sh"]
