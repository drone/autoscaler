// Copyright 2018 Drone.IO Inc
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package google

import (
	"io/ioutil"
	"net/http"
	"strings"
	"time"

	"github.com/drone/autoscaler/drivers/internal/userdata"
	"golang.org/x/time/rate"

	"google.golang.org/api/compute/v1"
)

// Option configures a Digital Ocean provider option.
type Option func(*provider)

// trimAll trims leading/trailing whitespace from each entry. envconfig
// splits comma-separated env vars on "," without trimming, so
// "n1-standard-2, n1-standard-4" would otherwise produce a second entry
// with a leading space that GCE would reject as an invalid resource name.
func trimAll(vals []string) []string {
	if len(vals) == 0 {
		return vals
	}
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = strings.TrimSpace(v)
	}
	return out
}

// WithClient returns an option to set the default http
// Client used with the Google Compute provider.
func WithClient(client *http.Client) Option {
	return func(p *provider) {
		service, err := compute.New(client)
		if err != nil {
			panic(err)
		}
		p.service = service
	}
}

// WithDiskSize returns an option to set the instance disk
// size in gigabytes.
func WithDiskSize(diskSize int64) Option {
	return func(p *provider) {
		p.diskSize = diskSize
	}
}

// WithDiskType returns an option to set the instance disk type.
func WithDiskType(diskType string) Option {
	return func(p *provider) {
		p.diskType = diskType
	}
}

// WithDiskTypeAlt returns an option to set the disk type to use with each
// corresponding fallback machine type, aligned index-for-index with
// WithMachineTypeAlt. New returns an error if the lengths don't match.
func WithDiskTypeAlt(diskTypes []string) Option {
	return func(p *provider) {
		p.diskTypesAlt = trimAll(diskTypes)
	}
}

// WithLabels returns an option to set the metadata labels.
func WithLabels(labels map[string]string) Option {
	return func(p *provider) {
		p.labels = labels
	}
}

// WithMachineImage returns an option to set the image.
func WithMachineImage(image string) Option {
	return func(p *provider) {
		p.image = image
	}
}

// WithMachineType returns an option to set the instance type.
func WithMachineType(size string) Option {
	return func(p *provider) {
		p.size = size
	}
}

// WithMachineTypeAlt returns an option to set fallback instance types.
func WithMachineTypeAlt(sizes []string) Option {
	return func(p *provider) {
		p.sizesAlt = trimAll(sizes)
	}
}

// WithNetwork returns an option to set the network.
func WithNetwork(network string) Option {
	return func(p *provider) {
		p.network = network
	}
}

// WithSubNetwork returns an option to set the subnetwork.
func WithSubnetwork(subnetwork string) Option {
	return func(p *provider) {
		p.subnetwork = subnetwork
	}
}

// WithStackType returns an option to set the stack type for the instance.
func WithStackType(stackType string) Option {
	return func(p *provider) {
		p.stackType = stackType
	}
}

// WithPrivateIP returns an option to set the private IP address.
func WithPrivateIP(private bool) Option {
	return func(p *provider) {
		p.privateIP = private
	}
}

// WithProject returns an option to set the project.
func WithProject(project string) Option {
	return func(p *provider) {
		p.project = project
	}
}

// WithTags returns an option to set the resource tags.
func WithTags(tags ...string) Option {
	return func(p *provider) {
		p.tags = tags
	}
}

// WithUserData returns an option to set the cloud-init
// template from text.
func WithUserData(text string) Option {
	return func(p *provider) {
		if text != "" {
			p.userdata = userdata.Parse(text)
		}
	}
}

// WithUserDataFile returns an option to set the cloud-init
// template from file.
func WithUserDataFile(filepath string) Option {
	return func(p *provider) {
		if filepath != "" {
			b, err := ioutil.ReadFile(filepath)
			if err != nil {
				panic(err)
			}
			p.userdata = userdata.Parse(string(b))
		}
	}
}

// WithUserDataKey allows to set the user data key for Google Cloud Platform
// This allows user to set either user-data or a startup script
func WithUserDataKey(text string) Option {
	return func(p *provider) {
		if text != "" {
			p.userdataKey = text
		}
	}
}

// WithZone returns an option to set the target zone.
func WithZones(zones ...string) Option {
	return func(p *provider) {
		p.zones = zones
	}
}

// WithScopes returns an option to set the scopes.
func WithScopes(scopes ...string) Option {
	return func(p *provider) {
		p.scopes = scopes
	}
}

// WithServiceAccountEmail returns an option to set the ServiceAccountEmail.
func WithServiceAccountEmail(email string) Option {
	return func(p *provider) {
		p.serviceAccountEmail = email
	}
}

func WithRateLimit(limitAmount int) Option {
	return func(p *provider) {
		limit := rate.Every(1 * time.Second / time.Duration(limitAmount))
		p.rateLimiter = rate.NewLimiter(limit, 1)
	}
}

// WithCreateTimeout returns an option to set createTimeout, the upper bound
// on one Create attempt. Zero or negative (the default) applies no limit of
// its own, so only the caller's context deadline bounds Create.
func WithCreateTimeout(timeout time.Duration) Option {
	return func(p *provider) {
		p.createTimeout = timeout
	}
}
