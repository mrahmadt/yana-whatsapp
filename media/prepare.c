// Linux helper. Fail closed if the kernel cannot restrict file access.
#define _GNU_SOURCE
#include <fcntl.h>
#include <linux/landlock.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/prctl.h>
#include <sys/resource.h>
#include <sys/syscall.h>
#include <unistd.h>

#define CHECK(test) do { if (!(test)) return 70; } while (0)

static int allow(int rules, const char *path) {
    struct landlock_path_beneath_attr attr = {
        .parent_fd = open(path, O_PATH | O_CLOEXEC),
        .allowed_access = LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_EXECUTE,
    };
    if (attr.parent_fd < 0) return -1;
    int result = syscall(SYS_landlock_add_rule, rules, LANDLOCK_RULE_PATH_BENEATH, &attr, 0);
    close(attr.parent_fd);
    return result;
}

int main(int argc, char **argv) {
    CHECK(argc == 2 && (!strcmp(argv[1], "mov") || !strcmp(argv[1], "ogg")));
    CHECK(!close_range(3, ~0U, 0) && !clearenv() && !setenv("MALLOC_ARENA_MAX", "2", 1));
    CHECK(!prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0));
    CHECK(!setrlimit(RLIMIT_CPU, &(struct rlimit){8, 8}));
    CHECK(!setrlimit(RLIMIT_AS, &(struct rlimit){384UL << 20, 384UL << 20}));

    // A normal MP4 can have its index at the end. Use a seekable, sealed
    // memory file, with no session directory or temporary file involved.
    int input = memfd_create("clip", MFD_ALLOW_SEALING);
    CHECK(input >= 0);
    char buf[32768];
    ssize_t n, total = 0;
    while ((n = read(0, buf, sizeof buf)) > 0) {
        total += n;
        CHECK(total <= (4 << 20) && write(input, buf, n) == n);
    }
    CHECK(n == 0 && lseek(input, 0, SEEK_SET) == 0);
    CHECK(!fcntl(input, F_ADD_SEALS, F_SEAL_SEAL | F_SEAL_WRITE | F_SEAL_GROW | F_SEAL_SHRINK));
    CHECK(dup2(input, 0) == 0);
    close(input);

    // All filesystem rights through ABI 3 (including truncate).
    struct landlock_ruleset_attr attr = {.handled_access_fs = (1ULL << 15) - 1};
    int rules = syscall(SYS_landlock_create_ruleset, &attr, sizeof attr, 0);
    CHECK(rules >= 0);
    CHECK(!allow(rules, "/usr/lib") && !allow(rules, "/usr/bin/ffmpeg"));
    CHECK(!syscall(SYS_landlock_restrict_self, rules, 0));
    close(rules);
    execl("/usr/bin/ffmpeg", "ffmpeg", "-v", "error", "-protocol_whitelist", "file,pipe",
          "-xerror", "-nostdin", "-threads", "1", "-f", argv[1], "-i", "/proc/self/fd/0",
          "-map", "0:a:0", "-threads", "1", "-ar", "16000", "-ac", "1", "-c:a", "aac",
          "-b:a", "64k", "-movflags", "empty_moov+default_base_moof", "-frag_duration", "1000000",
          "-f", "mp4", "pipe:1", NULL);
    return 71;
}
