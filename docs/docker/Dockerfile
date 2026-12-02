# The release binary links glibc (nostrdb is cgo), so the base is Debian,
# not Alpine: Alpine's musl can't load it. The binary is built against
# glibc 2.35, so bookworm's 2.36 runs it.
FROM debian:bookworm-slim

# Install dependencies for downloading and extracting releases
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl jq tar gzip && rm -rf /var/lib/apt/lists/*

WORKDIR /tmp

# Detect architecture and download appropriate release
RUN ARCH=$(uname -m) && \
    case $ARCH in \
        x86_64) GRAIN_ARCH="amd64" ;; \
        aarch64) GRAIN_ARCH="arm64" ;; \
        *) echo "Unsupported architecture: $ARCH" && exit 1 ;; \
    esac && \
    echo "Detected architecture: $ARCH -> grain-linux-$GRAIN_ARCH" && \
    LATEST_RELEASE=$(curl -s https://api.github.com/repos/0ceanslim/grain/releases/latest | jq -r .tag_name) && \
    echo "Downloading GRAIN version: $LATEST_RELEASE for linux-$GRAIN_ARCH" && \
    DOWNLOAD_URL="https://github.com/0ceanslim/grain/releases/download/$LATEST_RELEASE/grain-linux-$GRAIN_ARCH.tar.gz" && \
    curl -L "$DOWNLOAD_URL" -o grain-release.tar.gz && \
    echo "Extracting release..." && \
    tar -xzf grain-release.tar.gz && \
    EXTRACTED_DIR=$(tar -tzf grain-release.tar.gz | head -1 | cut -f1 -d"/") && \
    echo "Moving files from $EXTRACTED_DIR to /app..." && \
    mkdir -p /app && \
    mv "$EXTRACTED_DIR"/* /app/ && \
    chmod +x /app/grain && \
    rm -rf /tmp/*

WORKDIR /app

# Create non-root user for security
RUN groupadd -g 1001 grain && \
    useradd -m -s /bin/sh -u 1001 -g grain grain && \
    chown -R grain:grain /app

# Pre-create grain's data directory with the right ownership so a fresh
# named volume mounted on /home/grain/.grain inherits grain:grain
# rather than root:root (which would block the non-root user from
# writing and crash-loop the container). See #70.
RUN mkdir -p /home/grain/.grain && chown -R grain:grain /home/grain/.grain

USER grain

EXPOSE 8181

HEALTHCHECK --interval=30s --timeout=10s --start-period=5s --retries=3 \
  CMD curl -fsS -o /dev/null http://localhost:8181/ || exit 1

CMD ["./grain"]