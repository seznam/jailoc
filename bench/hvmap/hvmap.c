// hvmap tries hv_vm_map on file mappings made the ways a virtio-fs DAX
// window can be backed, and prints which HVF permission sets each accepts.
// For every accepted mapping it then writes new bytes to the file through a
// separate descriptor and reads them back through the mapping, to show
// whether the mapping still sees the file (a copy-on-write break would not).
//
// Build and run on Apple silicon (see run.sh):
//   clang -O2 -o hvmap hvmap.c -framework Hypervisor
//   codesign --entitlements entitlements.plist --force -s - hvmap
//   ./hvmap
#include <Hypervisor/Hypervisor.h>
#include <errno.h>
#include <fcntl.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>

#define GPA 0x100000000ULL
#define WINDOW (2u << 20)

static const struct {
  const char *name;
  hv_memory_flags_t flags;
} hvflags[] = {
    {"R", HV_MEMORY_READ},
    {"RX", HV_MEMORY_READ | HV_MEMORY_EXEC},
    {"RW", HV_MEMORY_READ | HV_MEMORY_WRITE},
    {"RWX", HV_MEMORY_READ | HV_MEMORY_WRITE | HV_MEMORY_EXEC},
};

static int make_file(const char *path, off_t size) {
  int fd = open(path, O_RDWR | O_CREAT | O_TRUNC, 0600);
  if (fd < 0 || ftruncate(fd, size) != 0) {
    perror(path);
    exit(1);
  }
  close(fd);
  return 0;
}

// coherent writes a fresh token into the file at offset 0 and reports
// whether the mapping shows it.
static const char *coherent(const char *path, volatile uint8_t *m) {
  static unsigned seq;
  char tok[32];
  int n = snprintf(tok, sizeof tok, "tok-%u-%d", ++seq, getpid());
  int fd = open(path, O_RDWR);
  if (fd < 0 || pwrite(fd, tok, n, 0) != n) {
    perror("pwrite");
    exit(1);
  }
  close(fd);
  return memcmp((const void *)m, tok, n) == 0 ? "yes" : "NO";
}

int main(void) {
  hv_return_t r = hv_vm_create(NULL);
  if (r != HV_SUCCESS) {
    fprintf(stderr, "hv_vm_create: 0x%x (missing com.apple.security.hypervisor?)\n", r);
    return 1;
  }
  char dir[] = "/tmp/hvmap.XXXXXX";
  if (!mkdtemp(dir)) {
    perror("mkdtemp");
    return 1;
  }
  const off_t sizes[] = {16 << 10, WINDOW};
  const int opens[] = {O_RDONLY, O_RDWR};
  const int kinds[] = {MAP_SHARED, MAP_PRIVATE};
  const int prots[] = {PROT_READ, PROT_READ | PROT_WRITE};

  printf("%-6s %-8s %-8s %-6s %-4s %-12s %s\n", "file", "open", "mmap", "prot",
         "hv", "hv_vm_map", "sees file writes");
  for (size_t si = 0; si < 2; si++) {
    char path[64];
    snprintf(path, sizeof path, "%s/f%zu", dir, si);
    make_file(path, sizes[si]);
    for (size_t oi = 0; oi < 2; oi++)
      for (size_t ki = 0; ki < 2; ki++)
        for (size_t pi = 0; pi < 2; pi++)
          for (size_t hi = 0; hi < 4; hi++) {
            int fd = open(path, opens[oi]);
            if (fd < 0) {
              perror("open");
              return 1;
            }
            void *m = mmap(NULL, WINDOW, prots[pi], kinds[ki], fd, 0);
            int merr = errno;
            close(fd);
            const char *res, *coh = "-";
            char buf[32];
            if (m == MAP_FAILED) {
              snprintf(buf, sizeof buf, "mmap %s", strerror(merr));
              res = buf;
            } else {
              r = hv_vm_map(m, GPA, WINDOW, hvflags[hi].flags);
              if (r == HV_SUCCESS) {
                res = "ok";
                coh = coherent(path, m);
                hv_vm_unmap(GPA, WINDOW);
              } else {
                snprintf(buf, sizeof buf, "0x%x", r);
                res = buf;
              }
              munmap(m, WINDOW);
            }
            printf("%-6s %-8s %-8s %-6s %-4s %-12s %s\n",
                   si ? "2M" : "16K", oi ? "RDWR" : "RDONLY",
                   ki ? "PRIVATE" : "SHARED", pi ? "RW" : "R", hvflags[hi].name,
                   res, coh);
          }
    unlink(path);
  }
  rmdir(dir);
  return 0;
}
