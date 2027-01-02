BINARY = main
PROTO_TAGS = nowatchdog,gomuks,toxoverhttp,emailimap,outlookgraph,matrixlite,misskey,zhihu,bilibili,xhs
# noauth toutiao,weibo,coolapk,bdtieba(流量大),hongguo,
TAGS = $(PROTO_TAGS)

BUILD_CMD = CGO_ENABLED=1 go build -v -tags $(TAGS) -o $(BINARY)

define POST_BUILD
	@case "$$(uname -s)" in \
		Linux) \
			echo "==> setcap cap_net_admin+eip on $(BINARY)"; \
			sudo setcap cap_net_admin+eip $(BINARY); \
			getcap $(BINARY);; \
		Darwin) \
			echo "==> macOS: run with sudo for utun device"; \
			sudo chown root:wheel $(BINARY) && sudo chmod u+s $(BINARY);; \
		*) \
			echo "==> warning: unknown OS $$(uname -s), setcap/setuid skipped";; \
	esac
endef

# about 33M
all:
	$(BUILD_CMD)
	$(POST_BUILD)

# about 30M
nodht: TAGS := curlrt,curlfp,nodht,nopubsub,$(PROTO_TAGS)
nodht: all

### for envs node, supt dht and out sites, but no cbx
4envs: TAGS := curlrt,curlfp,dht,nox11,tgbot,twibot,discord
4envs: all
4envs:
	mv main main.4envs

# about 31M
# with dht but no protos
noproto: TAGS := curlrt,curlfp,nowatchdog
noproto: all

# about 28M
min: TAGS := curlrt,curlfp,nodht,nopubsub,nowatchdog
min: all

# about 28M, with noauth proto
# for bak osx
min2: TAGS := curlrt,curlfp,nodht,nopubsub,nowatchdog,toutiao,weibo,coolapk,hongguo
min2: all

NDK_DIR = /opt/android-ndk
# NDK_DIR = /opt/android-ndk-r25c
NDK_HOST = $(shell uname -s | tr A-Z a-z)-x86_64
LLVM_DIR = $(NDK_DIR)/toolchains/llvm/prebuilt/$(NDK_HOST)
ANDROID_API ?= 23

# anet uses //go:linkname to net.zoneCache; Go >=1.23 linker needs this off.
ANET_LDFLAGS = -ldflags=-checklinkname=0

AARCH64_TRIPLE = aarch64-linux-android
ARMV7_TRIPLE   = armv7a-linux-androideabi
ARMV7_TRIPLE_C = arm-linux-androideabi

AARCH64_SYSROOT_CFLAGS = --target=$(AARCH64_TRIPLE)$(ANDROID_API) \
	--sysroot=$(NDK_DIR)/sysroot \
	-isystem $(NDK_DIR)/sysroot/usr/include/$(AARCH64_TRIPLE)
ARMV7_SYSROOT_CFLAGS = --target=$(ARMV7_TRIPLE)$(ANDROID_API) \
	--sysroot=$(NDK_DIR)/sysroot \
	-isystem $(NDK_DIR)/sysroot/usr/include/$(ARMV7_TRIPLE_C)

# static not used
ARM64_VCPKG_CFLAGS = -I/opt/vcpkg/installed/arm64-android-release/include
# ARM64_VCPKG_LDFLAGS = -lssl -lcrypto -lz -L/opt/vcpkg/installed/arm64-android-release/lib

ARMV7_VCPKG_CFLAGS = -I/opt/vcpkg/installed/arm-neon-android/include
# ARMV7_VCPKG_LDFLAGS = -lssl -lcrypto -lz -L/opt/vcpkg/installed/arm-neon-android/lib

AARCH64_GCC_DIR = $(NDK_DIR)/toolchains/$(AARCH64_TRIPLE)-4.9/prebuilt/$(NDK_HOST)
ARMV7_GCC_DIR   = $(NDK_DIR)/toolchains/$(ARMV7_TRIPLE_C)-4.9/prebuilt/$(NDK_HOST)

AARCH64_PLATFORM_LIB = $(NDK_DIR)/platforms/android-$(ANDROID_API)/arch-arm64/usr/lib
ARMV7_PLATFORM_LIB   = $(NDK_DIR)/platforms/android-$(ANDROID_API)/arch-arm/usr/lib

AARCH64_SYSROOT_LDFLAGS = --target=$(AARCH64_TRIPLE)$(ANDROID_API) \
	--sysroot=$(NDK_DIR)/sysroot \
	--gcc-toolchain=$(AARCH64_GCC_DIR) \
	-B $(AARCH64_PLATFORM_LIB) \
	-L $(AARCH64_PLATFORM_LIB) \
	-lc -llog -landroid
ARMV7_SYSROOT_LDFLAGS = --target=$(ARMV7_TRIPLE)$(ANDROID_API) \
	--sysroot=$(NDK_DIR)/sysroot \
	--gcc-toolchain=$(ARMV7_GCC_DIR) \
	-B $(ARMV7_PLATFORM_LIB) \
	-L $(ARMV7_PLATFORM_LIB) \
	-lc -llog -landroid

X86_64_TRIPLE = x86_64-linux-android

X86_64_SYSROOT_CFLAGS = --target=$(X86_64_TRIPLE)$(ANDROID_API) \
	--sysroot=$(NDK_DIR)/sysroot \
	-isystem $(NDK_DIR)/sysroot/usr/include/$(X86_64_TRIPLE)

X86_64_GCC_DIR = $(NDK_DIR)/toolchains/$(X86_64_TRIPLE)-4.9/prebuilt/$(NDK_HOST)

X86_64_PLATFORM_LIB = $(NDK_DIR)/platforms/android-$(ANDROID_API)/arch-x86_64/usr/lib

X86_64_SYSROOT_LDFLAGS = --target=$(X86_64_TRIPLE)$(ANDROID_API) \
	--sysroot=$(NDK_DIR)/sysroot \
	--gcc-toolchain=$(X86_64_GCC_DIR) \
	-B $(X86_64_PLATFORM_LIB) \
	-L $(X86_64_PLATFORM_LIB) \
	-lc -llog -landroid

# full with append ,$(TAGS)
a64:
	CGO_ENABLED=1 GOOS=android GOARCH=arm64 \
	CC=$(LLVM_DIR)/bin/clang \
	CGO_CFLAGS="-isystem $(CURDIR)/android/include $(AARCH64_SYSROOT_CFLAGS) $(ARM64_VCPKG_CFLAGS) " \
	CGO_LDFLAGS="$(AARCH64_SYSROOT_LDFLAGS)  $(ARM64_VCPKG_LDFLAGS) " \
	go build -v -tags curlrt,curlfp,nodht,nopubsub,nowatchdog $(ANET_LDFLAGS) -o $(BINARY).arm64

a32:
	CGO_ENABLED=1 GOOS=android GOARCH=arm GOARM=7 \
	CC=$(LLVM_DIR)/bin/clang \
	CGO_CFLAGS="-isystem $(CURDIR)/android/include $(ARMV7_SYSROOT_CFLAGS) $(ARMV7_VCPKG_CFLAGS) " \
	CGO_LDFLAGS="$(ARMV7_SYSROOT_LDFLAGS) $(ARMV7_VCPKG_LDFLAGS) " \
	go build -v -tags curlrt,curlfp,nodht,nopubsub,nowatchdog $(ANET_LDFLAGS) -o $(BINARY).arm32

tunhelper-a64:
	cd ../libp2px && CGO_ENABLED=0 GOOS=android GOARCH=arm64 go build -v -o "$(CURDIR)/tunhelper.arm64" ./cmd/tunhelper

tunhelper-a32:
	cd ../libp2px && CGO_ENABLED=0 GOOS=android GOARCH=arm GOARM=7 go build -v -o "$(CURDIR)/tunhelper.arm32" ./cmd/tunhelper

a64so:
	CGO_ENABLED=1 GOOS=android GOARCH=arm64 \
	CC=$(LLVM_DIR)/bin/clang \
	CGO_CFLAGS="-isystem $(CURDIR)/android/include $(AARCH64_SYSROOT_CFLAGS) $(ARM64_VCPKG_CFLAGS) " \
	CGO_LDFLAGS="$(AARCH64_SYSROOT_LDFLAGS)  $(ARM64_VCPKG_LDFLAGS) " \
	go build -v -tags curlrt,curlfp,nodht,nopubsub,nowatchdog $(ANET_LDFLAGS) -buildmode=c-shared -o lib$(BINARY).arm64.so
