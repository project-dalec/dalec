# Managed here so Dependabot keeps the pinned images up to date.
FROM tonistiigi/binfmt:qemu-v10.2.3@sha256:400a4873b838d1b89194d982c45e5fb3cda4593fbfd7e08a02e76b03b21166f0 AS binfmt

FROM alpine:3.21@sha256:bc21487101ae47172509130ee1092cc273a831968d64b617776d1f69c81e42ab AS build
ARG QEMU_RESERVED_VA=0x1000000000
RUN apk add --no-cache gcc musl-dev
WORKDIR /src
COPY --from=binfmt /usr/bin/qemu-aarch64 ./qemu-aarch64
COPY wrapper.c ./
RUN mkdir -p /out && \
    gcc -static -O2 -Wall -Wextra -Werror \
      -DQEMU_RESERVED_VA_DEFAULT="\"${QEMU_RESERVED_VA}\"" \
      -o /out/qemu-aarch64 wrapper.c && \
    ! readelf -l /out/qemu-aarch64 | grep -q INTERP

FROM binfmt
COPY --from=build /out/qemu-aarch64 /usr/bin/qemu-aarch64
