package v1beta1

type Instructions struct {
	SkipImages      bool `json:"skipImages,omitempty"`
	SkipManifests   bool `json:"skipManifests,omitempty"`
	SkipRKE2        bool `json:"skipRKE2,omitempty"`
	SkipHarvesterOS bool `json:"skipHarvesterOS,omitempty"`
}
