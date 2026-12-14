# Copy Go without the feature's remote tag lookup; the feature still configures its environment.
FROM golang:1.26.0-bookworm@sha256:2a0ba12e116687098780d3ce700f9ce3cb340783779646aafbabed748fa6677c AS go-toolchain

# Pinned as tag@digest so Dependabot can follow the tag. Codespaces' Dev Containers CLI 0.83.3 logs
# "Could not parse image name" for that form, then pulls and reads the image anyway.
FROM mcr.microsoft.com/devcontainers/base:ubuntu-24.04@sha256:d94c97dd9cacf183d0a6fd12a8e87b526e9e928307674ae9c94139139c0c6eae

COPY --from=go-toolchain /usr/local/go /usr/local/go
COPY lib.sh /usr/local/lib/abom/lib.sh

# A mirror mid-sync can index a package it does not serve yet, so a failed install fetches the index again.
RUN . /usr/local/lib/abom/lib.sh \
    && export ABOM_RETRY_DELAY="${ABOM_RETRY_DELAY:-30}" \
    && packages() { \
        apt-get update -o Acquire::Retries=3 \
        && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends -o Acquire::Retries=3 \
            graphviz iptables sqlite3 unzip; \
    } \
    && retry packages \
    && rm -rf /var/lib/apt/lists/*

# Demo runs as its own user, so the firewall can confine it to loopback without confining the
# editor. A Codespace runs this container on its VM's network, where that rule matches the user ID
# across the VM, so the ID is one outside the range the VM's own services take. The editor's user
# joins its group to read and edit the practice query pack, and may run commands as it: the base
# image lets vscode run commands as root alone.
RUN useradd --uid 4999 --user-group --create-home --shell /usr/sbin/nologin abom-demo \
    && usermod -aG abom-demo vscode \
    && echo 'vscode ALL=(abom-demo) NOPASSWD: ALL' >/etc/sudoers.d/abom-demo \
    && chmod 0440 /etc/sudoers.d/abom-demo \
    && visudo --check --quiet
