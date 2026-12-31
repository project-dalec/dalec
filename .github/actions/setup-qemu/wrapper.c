#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/auxv.h>
#include <sys/syscall.h>
#include <unistd.h>

#ifndef MFD_CLOEXEC
#define MFD_CLOEXEC 0x0001U
#endif
#ifndef MFD_EXEC
#define MFD_EXEC 0x0010U
#endif
#ifndef QEMU_RESERVED_VA_DEFAULT
#define QEMU_RESERVED_VA_DEFAULT "0x1000000000"
#endif

__asm__(
    ".section .rodata\n"
    ".balign 16\n"
    ".global qemu_bin_start\n"
    "qemu_bin_start:\n"
    ".incbin \"qemu-aarch64\"\n"
    ".global qemu_bin_end\n"
    "qemu_bin_end:\n"
    ".previous\n"
);

extern const unsigned char qemu_bin_start[];
extern const unsigned char qemu_bin_end[];

int main(int argc, char **argv, char **envp) {
    (void)argc;

    size_t rem = (size_t)(qemu_bin_end - qemu_bin_start);
    if (rem == 0) {
        fprintf(stderr, "qemu-aarch64-wrapper: embedded qemu-aarch64 binary is empty\n");
        return 127;
    }

    // Best-effort close AT_EXECFD opened by binfmt_misc (C/O flags) so it is
    // not leaked into the emulated process after execveat resets auxv.
    errno = 0;
    unsigned long execfd = getauxval(AT_EXECFD);
    if (errno == 0) {
        close((int)execfd);
    }

    int fd = (int)syscall(SYS_memfd_create, "qemu-aarch64", MFD_CLOEXEC | MFD_EXEC);
    if (fd < 0 && errno == EINVAL) {
        // Kernels < 6.3 do not recognize MFD_EXEC; fall back to MFD_CLOEXEC.
        fd = (int)syscall(SYS_memfd_create, "qemu-aarch64", MFD_CLOEXEC);
    }
    if (fd < 0) {
        perror("qemu-aarch64-wrapper: memfd_create");
        return 127;
    }

    const unsigned char *p = qemu_bin_start;
    while (rem > 0) {
        ssize_t n = write(fd, p, rem);
        if (n < 0) {
            if (errno == EINTR) {
                continue;
            }
            perror("qemu-aarch64-wrapper: write");
            return 127;
        }
        if (n == 0) {
            fprintf(stderr, "qemu-aarch64-wrapper: write: zero-byte write\n");
            return 127;
        }
        p += (size_t)n;
        rem -= (size_t)n;
    }

    char **new_envp = envp;
    const char *default_va = QEMU_RESERVED_VA_DEFAULT;
    if (default_va[0] != '\0') {
        const char *prefix = "QEMU_RESERVED_VA=";
        size_t prefix_len = strlen(prefix);
        size_t envc = 0;
        int has_va = 0;
        for (; envp[envc] != NULL; envc++) {
            if (strncmp(envp[envc], prefix, prefix_len) == 0) {
                has_va = 1;
            }
        }

        if (!has_va) {
            new_envp = malloc((envc + 2) * sizeof(char *));
            if (!new_envp) {
                perror("qemu-aarch64-wrapper: malloc");
                return 127;
            }
            memcpy(new_envp, envp, envc * sizeof(char *));
            new_envp[envc] = "QEMU_RESERVED_VA=" QEMU_RESERVED_VA_DEFAULT;
            new_envp[envc + 1] = NULL;
        }
    }

    syscall(SYS_execveat, fd, "", argv, new_envp, AT_EMPTY_PATH);
    perror("qemu-aarch64-wrapper: execveat");
    return 127;
}
