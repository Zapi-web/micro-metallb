package announcer

//go:generate mockery --name Metrics
type Metrics interface {
	SetAnnouncedVIPs(n int)
	SetBGPSessionUp(peer string, asn uint32, up bool)
}
