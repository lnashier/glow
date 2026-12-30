module kafka

go 1.27.0

replace github.com/lnashier/glow => ../../../glow

require (
	github.com/lnashier/glow v0.0.0-00010101000000-000000000000
	github.com/twmb/franz-go v1.22.5
	github.com/twmb/franz-go/pkg/kadm v1.20.1
	github.com/twmb/franz-go/pkg/kfake v0.0.0-20261227173702-17d82d8f1ff0
	github.com/twmb/franz-go/pkg/kmsg v1.15.3
)

require (
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/pierrec/lz4/v4 v4.1.34 // indirect
	golang.org/x/sync v0.25.0 // indirect
)
