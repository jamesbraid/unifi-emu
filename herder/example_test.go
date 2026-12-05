package herder_test

import (
	"context"
	"errors"
	"log"
	"os"

	"github.com/jamesbraid/unifi-emu/herder"
)

// A harness starts the fleet, waits for it, and stops it at teardown. The
// network and inform URL belong to the caller's controller.
func ExampleStart() {
	run, err := herder.Start(herder.Options{
		Binary:         os.Getenv("UNIFI_TEST_HERDER_BIN"),
		SyntheticImage: os.Getenv("UNIFI_TEST_HERDER_SYNTHETIC_IMAGE"),
		Network:        "unifi-lab",
		InformURL:      "http://172.28.0.2:8080/inform",
		Devices:        []herder.RequestDevice{{Model: "USM8P"}, {Model: "U7PRO"}},
	})
	if errors.Is(err, herder.ErrNotConfigured) {
		log.Print("no herder; skipping")
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := run.Stop(); err != nil {
			log.Printf("%v\nherder stderr:\n%s", err, run.Stderr())
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), herder.DefaultStartupBudget)
	defer cancel()
	devices, err := run.Ready(ctx)
	var failed *herder.FailedError
	if errors.As(err, &failed) && failed.Code == herder.CodeImagePullFailed {
		log.Printf("the device image could not be pulled")
	}
	if err != nil {
		log.Print(err)
		return
	}
	// devices[i] was started for Devices[i]. Adopt by MAC: devices batched
	// into one container share an IP.
	log.Printf("switch %s, access point %s", devices[0].MAC, devices[1].MAC)
}
