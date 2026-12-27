/* A read-only connection to a database in WAL mode still creates its -wal file
** when there is none. This is the system's own file layer (a sqlite3_vfs),
** except that a -wal file has to exist already. */
#include <pthread.h>
#include "sqlite3.h"

static sqlite3_vfs readonly;

static int open_file(sqlite3_vfs *vfs, sqlite3_filename name, sqlite3_file *file, int flags, int *got) {
    sqlite3_vfs *os = sqlite3_vfs_find(0);
    if (flags & SQLITE_OPEN_WAL) flags &= ~SQLITE_OPEN_CREATE;
    return os->xOpen(os, name, file, flags, got);
}

static void add(void) {
    readonly = *sqlite3_vfs_find(0);
    readonly.pNext = 0;
    readonly.zName = "tincan-readonly";
    readonly.xOpen = open_file;
    sqlite3_vfs_register(&readonly, 0);
}

/* The layer's name, for sqlite3_open_v2. */
const char *tincan_sqlite_readonly(void) {
    static pthread_once_t once = PTHREAD_ONCE_INIT;
    pthread_once(&once, add);
    return "tincan-readonly";
}
