package main

import (
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/setup"
)

func provideBillingSpoolDirectory() service.BillingSpoolDirectory {
	return service.BillingSpoolDirectory(setup.GetDataDir())
}
