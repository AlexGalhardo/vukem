# Recording image: VHS plus the Go toolchain, curl and the vukem CLI.
FROM ghcr.io/charmbracelet/vhs:v2.0.0@sha256:7aeb3b71e4bb872e0177b6945a622c252ee9ced46b7a0007ede1b96c557799ca
RUN apt-get update && apt-get install -y --no-install-recommends curl ca-certificates \
	&& rm -rf /var/lib/apt/lists/*
ADD https://go.dev/dl/go1.27.4.linux-amd64.tar.gz /tmp/go.tgz
RUN tar -C /usr/local -xzf /tmp/go.tgz && rm /tmp/go.tgz
ENV PATH=/usr/local/go/bin:/root/go/bin:$PATH
COPY vukem /usr/local/bin/vukem
