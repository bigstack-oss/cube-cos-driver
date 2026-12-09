package enterprise

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// UpdateStore is the Advisor's firmware and fixpack package store: the
// chart's `updates` values.
type UpdateStore struct {
	Enabled bool
	// Storage is the PVC size, a Kubernetes quantity in Gi or Ti.
	Storage string
	// StorageClass is the PVC's class; empty uses the cluster default.
	StorageClass string
	// HostPath, when set, is an absolute node path used instead of the PVC.
	HostPath string
	// QuotaGiB caps what the Advisor stores; it must stay under Storage.
	QuotaGiB int
}

// Defaults for the package store: sized for a lab, on the cluster's storage.
const (
	DefaultUpdateStorage  = "100Gi"
	DefaultUpdateQuotaGiB = 80
)

// DefaultUpdateStore is what an install gets when the caller sends no settings.
func DefaultUpdateStore() UpdateStore {
	return UpdateStore{Enabled: true, Storage: DefaultUpdateStorage, QuotaGiB: DefaultUpdateQuotaGiB}
}

var (
	quantityRe     = regexp.MustCompile(`^([1-9][0-9]*)(Gi|Ti)$`)
	storageClassRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
)

// storageGiB parses a Gi/Ti quantity into GiB.
func storageGiB(q string) (int, error) {
	m := quantityRe.FindStringSubmatch(q)
	if m == nil {
		return 0, fmt.Errorf("storage %q must be a whole number of Gi or Ti (e.g. 100Gi)", q)
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, fmt.Errorf("storage %q: %v", q, err)
	}
	if m[2] == "Ti" {
		n *= 1024
	}
	return n, nil
}

// ResolveUpdateStore fills the defaults: nil means the default store, and an
// enabled store with no size or quota gets the default size and 80% of it.
func ResolveUpdateStore(u *UpdateStore) UpdateStore {
	if u == nil {
		return DefaultUpdateStore()
	}
	r := *u
	if !r.Enabled {
		return r
	}
	r.Storage = strings.TrimSpace(r.Storage)
	r.StorageClass = strings.TrimSpace(r.StorageClass)
	r.HostPath = strings.TrimSpace(r.HostPath)
	if r.Storage == "" {
		r.Storage = DefaultUpdateStorage
	}
	if r.QuotaGiB == 0 {
		if gib, err := storageGiB(r.Storage); err == nil {
			r.QuotaGiB = gib * 8 / 10
		}
	}
	return r
}

// ValidateUpdateStore checks a resolved store: quota under storage, a valid
// storage class name, and an absolute host path.
func ValidateUpdateStore(u UpdateStore) error {
	if !u.Enabled {
		return nil
	}
	gib, err := storageGiB(u.Storage)
	if err != nil {
		return err
	}
	if u.QuotaGiB <= 0 {
		return fmt.Errorf("quota must be a positive number of GiB, got %d", u.QuotaGiB)
	}
	if u.QuotaGiB >= gib {
		return fmt.Errorf("quota %d GiB must be less than storage %s (%d GiB)", u.QuotaGiB, u.Storage, gib)
	}
	if u.StorageClass != "" && (len(u.StorageClass) > 253 || !storageClassRe.MatchString(u.StorageClass)) {
		return fmt.Errorf("storage class %q is not a valid Kubernetes name", u.StorageClass)
	}
	if hp := u.HostPath; hp != "" {
		if !path.IsAbs(hp) {
			return fmt.Errorf("host path %q must be absolute", hp)
		}
		// helm --set splits on commas; a cleaned path rules out .. and //.
		if path.Clean(hp) != hp || hp == "/" || strings.ContainsAny(hp, ",=\n") {
			return fmt.Errorf("host path %q must be a clean directory path below / with no commas", hp)
		}
	}
	return nil
}

// advisorUpdates returns the store the install script applies.
func advisorUpdates(p InstallParams) UpdateStore {
	return ResolveUpdateStore(p.AdvisorUpdates)
}

// updateStoreArgs renders the store as the install script's arguments 10-14,
// each quoted so an empty one keeps its position.
func updateStoreArgs(u UpdateStore) string {
	if !u.Enabled {
		return "'false' '' '' '' ''"
	}
	return strings.Join([]string{"'true'", shellQuote(u.Storage), shellQuote(u.StorageClass),
		shellQuote(u.HostPath), shellQuote(strconv.Itoa(u.QuotaGiB))}, " ")
}
