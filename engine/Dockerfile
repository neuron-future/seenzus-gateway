FROM python:3.14-slim-trixie AS builder
ARG HA_VERSION=2026.12.2
ARG UV_INDEX_URL=https://pypi.org/simple
ARG SEENZUS_GATEWAY_LANGUAGES=en,zh-Hans
ENV VIRTUAL_ENV=/opt/venv PATH="/opt/venv/bin:$PATH" PYTHONDONTWRITEBYTECODE=1
ENV UV_HTTP_TIMEOUT=180 UV_HTTP_RETRIES=5
RUN sed -i 's|http://deb.debian.org|https://deb.debian.org|g' /etc/apt/sources.list.d/debian.sources \
    && apt-get -o Acquire::Retries=5 update \
    && (for n in 1 2 3 4 5; do apt-get install -y --no-install-recommends build-essential && exit 0; done; exit 1) \
    && rm -rf /var/lib/apt/lists/*
COPY engine/constraints-*.txt /build/
RUN --mount=type=cache,target=/root/.cache/uv python -m venv /opt/venv \
    && python -m pip install --index-url "$UV_INDEX_URL" --constraint "/build/constraints-${HA_VERSION}.txt" uv \
    && uv pip install --constraint "/build/constraints-${HA_VERSION}.txt" "homeassistant==${HA_VERSION}"
COPY engine/extract_base_reqs.py engine/prepare_image.py /build/
RUN --mount=type=cache,target=/root/.cache/uv python /build/extract_base_reqs.py \
    && uv pip install --constraint "/build/constraints-${HA_VERSION}.txt" -r /tmp/base-reqs.txt \
    && python -c "import aiofiles, aiohttp, ifaddr, requests, voluptuous; from Crypto.Cipher import AES; from Crypto.Util import Padding, strxor; from Crypto.Random import get_random_bytes" \
    && python /build/prepare_image.py \
    && uv pip uninstall pip \
    && find /opt/venv -type d -name __pycache__ -prune -exec rm -rf {} + \
    && find /opt/venv -type f -name '*.pyc' -delete

# MFA modules declare their bootstrap requirements outside integration manifests.
RUN --mount=type=cache,target=/root/.cache/uv python -c "from homeassistant.auth.mfa_modules.totp import REQUIREMENTS; print('\n'.join(REQUIREMENTS))" > /tmp/auth-reqs.txt \
    && uv pip install --constraint "/build/constraints-${HA_VERSION}.txt" -r /tmp/auth-reqs.txt \
    && find /opt/venv -type d -name __pycache__ -prune -exec rm -rf {} +

FROM builder AS wheels-amd64
FROM builder AS wheels-arm64
RUN --mount=type=bind,source=engine/trim_arm64.py,target=/build/trim_arm64.py python /build/trim_arm64.py

FROM wheels-${TARGETARCH} AS runtime-wheels
FROM python:3.14-slim-trixie AS filesystem
ARG HA_VERSION=2026.12.2
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata libturbojpeg0 \
    && mkdir -p /usr/share/licenses/debian \
    && dpkg-query -W -f='${binary:Package}\t${Version}\t${source:Package}\t${source:Version}\n' > /usr/share/licenses/debian/PACKAGES.tsv \
    && cp -L /etc/os-release /usr/share/licenses/debian/os-release \
    && cp -a /etc/apt/sources.list* /usr/share/licenses/debian/ \
    && cd /usr/share/doc && find -L . -name copyright -exec cp --parents {} /usr/share/licenses/debian/ \; \
    && rm -rf /usr/share/doc /usr/share/man /usr/share/info /var/lib/apt/lists/* \
              /usr/local/lib/python3.14/test /usr/local/lib/python3.14/idlelib /usr/local/lib/python3.14/tkinter \
              /usr/local/lib/python3.14/ensurepip /usr/local/lib/python3.14/site-packages/pip* /usr/local/bin/pip* \
    && find /usr/local/lib/python3.14 -type d -name __pycache__ -prune -exec rm -rf {} +
COPY --from=runtime-wheels /opt/venv /opt/venv
# Pre-create the directory so COPY --chmod cannot give it the file's 0644.
RUN install -d -m 0755 /usr/local/share/seenzus-gateway
COPY --chmod=0644 engine/configuration.yaml.tmpl /usr/local/share/seenzus-gateway/configuration.yaml
COPY LICENSE NOTICE THIRD_PARTY_NOTICES.txt /usr/local/share/licenses/seenzus-gateway/
COPY --chmod=0755 engine/entrypoint.sh /usr/local/bin/seenzus-gateway-engine-entry
RUN mkdir -p /etc/uv && printf '[pip]\ntarget = "/config/deps/ha-%s-py314"\n' "$HA_VERSION" >/etc/uv/uv.toml

# Export the cleaned filesystem once so deleted files do not survive in lower layers.
FROM scratch
LABEL org.opencontainers.image.documentation="https://github.com/neuron-future/seenzus-gateway-releases/releases"
ARG HA_VERSION=2026.12.2
COPY --from=filesystem / /
ENV LANG=C.UTF-8 VIRTUAL_ENV=/opt/venv PATH="/opt/venv/bin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
    PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 UV_NO_CACHE=1 UV_LINK_MODE=copy \
    UV_INDEX_URL=https://pypi.org/simple UV_CONFIG_FILE=/etc/uv/uv.toml PYTHONPATH=/config/deps/ha-${HA_VERSION}-py314
EXPOSE 8123
ENTRYPOINT ["/bin/sh","/usr/local/bin/seenzus-gateway-engine-entry"]
CMD ["python","-m","homeassistant","--config","/config"]
