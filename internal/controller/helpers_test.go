// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"crypto/rand"
	"encoding/hex"
	"errors"

	"k8s.io/apimachinery/pkg/api/resource"
)

// errUnreachableForTest stands in for a member that does not answer.
var errUnreachableForTest = errors.New("connection refused")

// randomSuffix names a namespace per spec, so objects from one case cannot be mistaken for
// another's. envtest does not garbage collect a namespace, which is why the specs do not share
// one.
func randomSuffix() string {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		panic("generate namespace suffix: " + err.Error())
	}
	return hex.EncodeToString(buf)
}

func resourceQuantity(value string) resource.Quantity {
	return resource.MustParse(value)
}

// dumpHost is the address a backup dump connects to, which is an argument rather than a variable:
// valkey-cli takes the password from the environment but not the address.
func dumpHost(args []string) string {
	for i, arg := range args {
		if arg == "-h" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}
