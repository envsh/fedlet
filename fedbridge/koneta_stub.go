//go:build !android
package main

// todo need ssl static +20M
// need ssl shared +1M
// bug: CANNOT LINK EXECUTABLE "./main.arm64": cannot locate symbol "SSL_get1_peer_certificate" "CRYPTO_free" ... referenced by "/data/data/com.termux/files/home/fedbrg/main.arm64"...
// android dont call koneta, only compile 
import _ "github.com/kitech/mkuse/koneta"


/*
#include <stdio.h>
#include <stdlib.h>

*/
import "C"

