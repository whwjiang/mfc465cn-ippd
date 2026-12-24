package bonjour

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"strconv"
	"sync"
)

// Service describes a DNS-SD / Bonjour service to advertise locally.
type Service struct {
	Name    string   // Instance name, e.g. "Brother MFC-465CN"
	Type    string   // e.g. "_ipp._tcp,_universal" or "_uscan._tcp"
	Port    int      // TCP port, e.g. 8631
	TXTRecs []string // key=value pairs
}

// DefaultServices returns the standard AirPrint (_ipp._tcp) and AirScan (_uscan._tcp)
// DNS-SD records for the Brother MFC-465CN local daemon.
func DefaultServices(name string, port int, uuid string, enableScan bool) []Service {
	svcs := []Service{
		{
			Name: name,
			Type: "_ipp._tcp,_universal",
			Port: port,
			TXTRecs: []string{
				"txtvers=1",
				"qtotal=1",
				"rp=ipp/print",
				"ty=" + name,
				"product=(" + name + ")",
				"pdl=image/pwg-raster,image/urf,image/jpeg,image/png",
				"URF=V1.4,CP1,W8,SRGB24,RS300-600,DM1,IS1,MT1",
				"Color=T",
				"Duplex=F",
				"air=none",
				"UUID=" + uuid,
			},
		},
	}
	if enableScan {
		svcs = append(svcs, Service{
			Name: name,
			Type: "_uscan._tcp",
			Port: port,
			TXTRecs: []string{
				"txtvers=1",
				"vers=2.63",
				"rs=eSCL",
				"ty=" + name,
				"pdl=image/jpeg,image/png",
				"cs=color,grayscale,binary",
				"is=platen,adf",
				"duplex=F",
				"UUID=" + uuid,
			},
		})
	}
	return svcs
}

// Advertiser manages native Bonjour registrations (via macOS /usr/bin/dns-sd
// or Linux avahi-publish-service) until ctx is canceled.
type Advertiser struct {
	logger *log.Logger
	wg     sync.WaitGroup
}

// Start registers all services using the host OS's native mDNS daemon without
// conflicting with macOS mDNSResponder on UDP 5353. Returns cleanly if no
// system DNS-SD tool is available.
func Start(ctx context.Context, svcs []Service, logger *log.Logger) *Advertiser {
	if logger == nil {
		logger = log.Default()
	}
	adv := &Advertiser{logger: logger}

	if dnsSD, err := exec.LookPath("dns-sd"); err == nil {
		for _, svc := range svcs {
			adv.spawnDNSSD(ctx, dnsSD, svc)
		}
		return adv
	}
	if avahi, err := exec.LookPath("avahi-publish-service"); err == nil {
		for _, svc := range svcs {
			adv.spawnAvahi(ctx, avahi, svc)
		}
		return adv
	}

	logger.Printf("bonjour: no system dns-sd or avahi-publish-service found; skipping mDNS advertisement")
	return adv
}

func (a *Advertiser) spawnDNSSD(ctx context.Context, bin string, svc Service) {
	// macOS dns-sd -R <Name> <Type> <Domain> <Port> [<TXT>...]
	args := []string{"-R", svc.Name, svc.Type, "local.", strconv.Itoa(svc.Port)}
	args = append(args, svc.TXTRecs...)
	cmd := exec.CommandContext(ctx, bin, args...)
	if err := cmd.Start(); err != nil {
		a.logger.Printf("bonjour: failed to start dns-sd for %s: %v", svc.Type, err)
		return
	}
	a.logger.Printf("bonjour: advertising %q (%s) on port %d via dns-sd", svc.Name, svc.Type, svc.Port)
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		_ = cmd.Wait()
	}()
}

func (a *Advertiser) spawnAvahi(ctx context.Context, bin string, svc Service) {
	// Avahi takes base type without subtype comma unless --subtype is used.
	baseType := svc.Type
	var subtype string
	for i := 0; i < len(svc.Type); i++ {
		if svc.Type[i] == ',' {
			baseType = svc.Type[:i]
			subtype = svc.Type[i+1:] + "._sub." + baseType
			break
		}
	}
	args := []string{}
	if subtype != "" {
		args = append(args, "--subtype="+subtype)
	}
	args = append(args, svc.Name, baseType, strconv.Itoa(svc.Port))
	args = append(args, svc.TXTRecs...)
	cmd := exec.CommandContext(ctx, bin, args...)
	if err := cmd.Start(); err != nil {
		a.logger.Printf("bonjour: failed to start avahi-publish-service for %s: %v", svc.Type, err)
		return
	}
	a.logger.Printf("bonjour: advertising %q (%s) on port %d via avahi", svc.Name, svc.Type, svc.Port)
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		_ = cmd.Wait()
	}()
}

// Wait blocks until all Bonjour child processes exit after ctx cancellation.
func (a *Advertiser) Wait() {
	a.wg.Wait()
}

// Describe returns a human-readable summary of a service registration.
func (s Service) Describe() string {
	return fmt.Sprintf("%s (%s :%d)", s.Name, s.Type, s.Port)
}
