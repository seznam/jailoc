//go:build darwin

package main

import "errors"

func guestCmd([]string) error { return errors.New("the guest side runs in the Linux VM") }

func infoCmd([]string) error { return errors.New("info runs in the Linux VM") }

func captureCmd([]string) error { return errors.New("capture runs in the Linux VM") }

func respawnCmd([]string) error { return errors.New("respawn runs in the Linux VM") }
