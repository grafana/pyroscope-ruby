ARG PLATFORM=x86_64
FROM quay.io/pypa/manylinux2014_${PLATFORM} AS manylinux
RUN manylinux-install-clang -v v22.1.8.1

FROM debian:trixie-slim AS openssl
# Renovate updates both ARGs together and expects them on adjacent lines.
# OPENSSL_TAG is the full upstream release tag, OPENSSL_SHA256 the hash of its .tar.gz asset.
ARG OPENSSL_TAG=openssl-3.5.10
ARG OPENSSL_SHA256=809c73022dfbda5dc7c6c6908cb838d59cbbace61c02f4e6b5cbf0b3c456ca03

RUN apt-get update \
    && apt-get install -y --no-install-recommends perl make curl ca-certificates \
    && rm -rf /var/lib/apt/lists/*

ENV PATH=/opt/clang/bin:$PATH
ENV CC=clang
ENV SOURCE_DATE_EPOCH=0

# Use the manylinux compiler and headers to preserve glibc 2.17 compatibility.
# Build OpenSSL from source
RUN --mount=type=bind,from=manylinux,source=/opt/clang,target=/opt/clang \
    --mount=type=bind,from=manylinux,source=/usr/include,target=/usr/include \
    --mount=type=bind,from=manylinux,source=/opt/rh/devtoolset-10,target=/opt/rh/devtoolset-10 \
    curl -fsSL "https://github.com/openssl/openssl/releases/download/${OPENSSL_TAG}/${OPENSSL_TAG}.tar.gz" \
    -o /tmp/openssl.tar.gz \
    && echo "${OPENSSL_SHA256}  /tmp/openssl.tar.gz" | sha256sum -c - \
    && tar xzf /tmp/openssl.tar.gz -C /tmp \
    && cd /tmp/${OPENSSL_TAG} \
    && ./config no-shared no-tests --prefix=/usr/local/openssl --openssldir=/etc/ssl \
    && make -j$(nproc) build_libs \
    && make install_dev \
    && if [ -d /usr/local/openssl/lib64 ]; then ln -s lib64 /usr/local/openssl/lib; fi \
    && cd / \
    && rm -rf /tmp/openssl*

FROM manylinux AS builder

ENV RUST_VERSION=1.99.1
RUN curl https://static.rust-lang.org/rustup/dist/$(arch)-unknown-linux-musl/rustup-init -o ./rustup-init \
    && chmod +x ./rustup-init \
    && ./rustup-init  -y --default-toolchain=${RUST_VERSION} --default-host=$(arch)-unknown-linux-gnu
ENV PATH=/root/.cargo/bin:$PATH

COPY --from=openssl /usr/local/openssl /usr/local/openssl
ENV OPENSSL_DIR=/usr/local/openssl
ENV OPENSSL_STATIC=1

WORKDIR /ext/rbspy

ADD ext/rbspy/ /ext/rbspy

# TODO --frozen
RUN --mount=type=cache,target=/root/.cargo/registry cargo build -p ffiruby --release

FROM ruby:4.0@sha256:d907e08a8558207d221f257afe1bfc3e274a12bac035d8bbc9049b01b5364140 AS builder-gem
WORKDIR /gem
ADD Gemfile Gemfile.lock LICENSE pyroscope.gemspec Rakefile README.md /gem/
ADD lib/pyroscope/version.rb /gem/lib/pyroscope/version.rb
ADD lib/pyroscope.rb /gem/lib/pyroscope.rb
ADD ext/rbspy/ /gem/ext/rbspy/


RUN bundle install


COPY --from=builder /ext/rbspy/target/release/librbspy.so lib/rbspy/rbspy.so
ARG TARGET_TASK
RUN rake ${TARGET_TASK}

FROM scratch
COPY --from=builder-gem /gem/pkg/ /pkg/
