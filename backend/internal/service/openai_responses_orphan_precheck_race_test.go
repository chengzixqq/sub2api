//go:build race

package service

// Race instrumentation can perturb the process-wide allocation count.
const checkOrphanPrecheckAllocations = false
