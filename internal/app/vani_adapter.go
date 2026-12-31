package app

import (
	"errors"
	"fmt"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// VaniDesktopApplication is the desktop automation application identifier for
// Vani when running desktop sessions bound to Vani's reviewed parameter catalog.
const VaniDesktopApplication = "vani-desktop"

// VaniDesktopAdapter adapts Vani desktop automation profiles by embedding
// DesktopAdapter and binding Vani's reviewed parameter catalog from
// profiles/vani.json (and policies/vani.json). Pure kind:"inputs" profiles
// continue to be refused by the desktop loader with ErrDesktopRefusesInputs.
type VaniDesktopAdapter struct {
	DesktopAdapter
	// CatalogApplication names the reviewed inputs catalog to bind.
	// Defaults to InputsApplication ("vani").
	CatalogApplication string
}

func (v *VaniDesktopAdapter) Application() string {
	if v.AppName != "" {
		return v.AppName
	}
	return VaniDesktopApplication
}

func (v *VaniDesktopAdapter) catalogApplication() string {
	if v.CatalogApplication != "" {
		return v.CatalogApplication
	}
	return InputsApplication
}

func (v *VaniDesktopAdapter) ResolveBinding(a *App, _ string, p Profile, raw []byte) (tenantBinding, error) {
	if p.Kind == ProfileKindInputs {
		return tenantBinding{}, ErrDesktopRefusesInputs
	}
	allowPolicy := func(prof Profile) (string, bool) {
		// Allow a Vani desktop profile with application:"vani" to reference
		// policy:"vani-desktop" so policies/vani.json remains a pure inputs catalog.
		if prof.Application == InputsApplication && prof.Policy == VaniDesktopApplication {
			return VaniDesktopApplication, true
		}
		return "", false
	}
	binding, err := resolveDesktopBinding(a, p, raw, allowPolicy)
	if err != nil {
		return tenantBinding{}, err
	}
	catalog, err := a.inputsProfile(v.catalogApplication())
	if err != nil {
		return tenantBinding{}, fmt.Errorf("vani desktop adapter failed to load reviewed parameter catalog: %w", err)
	}
	if len(binding.Profile.Parameters) == 0 {
		binding.Profile.Parameters = append([]workflow.Parameter(nil), catalog.Profile.Parameters...)
		return binding, nil
	}
	allowed := make(map[string]workflow.Parameter, len(catalog.Profile.Parameters))
	for _, param := range catalog.Profile.Parameters {
		allowed[param.Name] = param
	}
	for _, param := range binding.Profile.Parameters {
		reviewed, ok := allowed[param.Name]
		if !ok || reviewed != param {
			return tenantBinding{}, errors.New("vani desktop profile widens the reviewed parameter catalog")
		}
	}
	return binding, nil
}
