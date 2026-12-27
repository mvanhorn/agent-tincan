/* Read before sqlite3.c on Linux. glibc 2.29 gave log a new version, which
** the systems this program supports, back to glibc 2.27, do not have. This
** takes the one every glibc has. */
#if defined(__x86_64__)
__asm__(".symver log,log@GLIBC_2.2.5");
#elif defined(__aarch64__)
__asm__(".symver log,log@GLIBC_2.17");
#endif
