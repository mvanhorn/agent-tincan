# Links the Blood client against glibc 2.31, so it runs on systems back to
# glibc 2.27.
FROM ubuntu:20.04
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq ca-certificates make wget gnupg libc6-dev libgcc-9-dev binutils >/dev/null
RUN wget -qO /etc/apt/trusted.gpg.d/llvm.asc https://apt.llvm.org/llvm-snapshot.gpg.key \
 && echo "deb http://apt.llvm.org/focal/ llvm-toolchain-focal-18 main" > /etc/apt/sources.list.d/llvm.list \
 && apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq clang-18 lld-18 >/dev/null
ENV PATH=/usr/lib/llvm-18/bin:$PATH
