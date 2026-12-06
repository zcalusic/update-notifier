# Copyright © 2018 Zlatko Čalušić
#
# Use of this source code is governed by an MIT-style license that can be found in the LICENSE file.
#

BINDIR := $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)

.PHONY: default install uninstall

default: install

install:
	go install

uninstall:
	rm -f $(BINDIR)/update-notifier
