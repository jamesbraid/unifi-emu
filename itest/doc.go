// Package itest holds unifi-emu's live-controller integration tests. They
// boot real UniFi controllers and the emulator image through Testcontainers,
// so they live in a module of their own: Testcontainers and the Docker client
// never reach the dependency graph of the library that other projects import.
//
// The tests build only with -tags integration and need a Docker daemon. The
// untagged tests here cover the harness itself and need neither.
package itest
