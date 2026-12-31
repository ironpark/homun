package overlay

type symbolAction uint8

const (
	symUnknown symbolAction = iota
	symRewrite
	symPassthrough
	symUnsupported
)

const (
	injectOSImportPath       = "github.com/ironpark/homun/inject/os"
	injectFilepathImportPath = "github.com/ironpark/homun/inject/path/filepath"
	injectTimeImportPath     = "github.com/ironpark/homun/inject/time"
	injectSyncImportPath     = "github.com/ironpark/homun/inject/sync"
	injectNetImportPath      = "github.com/ironpark/homun/inject/net"
	injectRandV1ImportPath   = "github.com/ironpark/homun/inject/math/rand"
	injectRandV2ImportPath   = "github.com/ironpark/homun/inject/math/rand/v2"
	injectCovImportPath      = "github.com/ironpark/homun/inject/cov"
	schedImportPath          = "github.com/ironpark/homun/sched"
	simImportPath            = "github.com/ironpark/homun/sim"
)

// osSymbolPolicy classifies every exported symbol in Go 1.27's stdlib os package.
// Verified exhaustively by TestClosedWorldStdlibClassification.
var osSymbolPolicy = map[string]symbolAction{
	// Rewritten to github.com/ironpark/homun/inject/os.
	"Chmod":      symRewrite,
	"CopyFS":     symRewrite,
	"Create":     symRewrite,
	"CreateTemp": symRewrite,
	"DirFS":      symRewrite,
	"File":       symRewrite,
	"Lstat":      symRewrite,
	"Mkdir":      symRewrite,
	"MkdirAll":   symRewrite,
	"MkdirTemp":  symRewrite,
	"Open":       symRewrite,
	"OpenFile":   symRewrite,
	"OpenInRoot": symRewrite,
	"OpenRoot":   symRewrite,
	"ReadDir":    symRewrite,
	"ReadFile":   symRewrite,
	"Remove":     symRewrite,
	"RemoveAll":  symRewrite,
	"Rename":     symRewrite,
	"Root":       symRewrite,
	"SameFile":   symRewrite,
	"Stat":       symRewrite,
	"Truncate":   symRewrite,
	"WriteFile":  symRewrite,

	// Unsupported filesystem operations that would silently diverge from sim.Disk.
	"Chdir":    symUnsupported,
	"Chown":    symUnsupported,
	"Chtimes":  symUnsupported,
	"Lchown":   symUnsupported,
	"Link":     symUnsupported,
	"NewFile":  symUnsupported,
	"Pipe":     symUnsupported,
	"Readlink": symUnsupported,
	"Symlink":  symUnsupported,

	// Safe passthrough constants, error sentinels, pure types, and process/env/stdio utilities.
	"Args":                symPassthrough,
	"Clearenv":            symPassthrough,
	"DevNull":             symPassthrough,
	"DirEntry":            symPassthrough,
	"Environ":             symPassthrough,
	"ErrClosed":           symPassthrough,
	"ErrDeadlineExceeded": symPassthrough,
	"ErrExist":            symPassthrough,
	"ErrInvalid":          symPassthrough,
	"ErrNoDeadline":       symPassthrough,
	"ErrNoHandle":         symPassthrough,
	"ErrNotExist":         symPassthrough,
	"ErrPermission":       symPassthrough,
	"ErrProcessDone":      symPassthrough,
	"Executable":          symPassthrough,
	"Exit":                symPassthrough,
	"Expand":              symPassthrough,
	"ExpandEnv":           symPassthrough,
	"FileInfo":            symPassthrough,
	"FileMode":            symPassthrough,
	"FindProcess":         symPassthrough,
	"Getegid":             symPassthrough,
	"Getenv":              symPassthrough,
	"Geteuid":             symPassthrough,
	"Getgid":              symPassthrough,
	"Getgroups":           symPassthrough,
	"Getpagesize":         symPassthrough,
	"Getpid":              symPassthrough,
	"Getppid":             symPassthrough,
	"Getuid":              symPassthrough,
	"Getwd":               symPassthrough,
	"Hostname":            symPassthrough,
	"Interrupt":           symPassthrough,
	"IsExist":             symPassthrough,
	"IsNotExist":          symPassthrough,
	"IsPathSeparator":     symPassthrough,
	"IsPermission":        symPassthrough,
	"IsTimeout":           symPassthrough,
	"Kill":                symPassthrough,
	"LinkError":           symPassthrough,
	"LookupEnv":           symPassthrough,
	"ModeAppend":          symPassthrough,
	"ModeCharDevice":      symPassthrough,
	"ModeDevice":          symPassthrough,
	"ModeDir":             symPassthrough,
	"ModeExclusive":       symPassthrough,
	"ModeIrregular":       symPassthrough,
	"ModeNamedPipe":       symPassthrough,
	"ModePerm":            symPassthrough,
	"ModeSetgid":          symPassthrough,
	"ModeSetuid":          symPassthrough,
	"ModeSocket":          symPassthrough,
	"ModeSticky":          symPassthrough,
	"ModeSymlink":         symPassthrough,
	"ModeTemporary":       symPassthrough,
	"ModeType":            symPassthrough,
	"NewSyscallError":     symPassthrough,
	"O_APPEND":            symPassthrough,
	"O_CREATE":            symPassthrough,
	"O_EXCL":              symPassthrough,
	"O_RDONLY":            symPassthrough,
	"O_RDWR":              symPassthrough,
	"O_SYNC":              symPassthrough,
	"O_TRUNC":             symPassthrough,
	"O_WRONLY":            symPassthrough,
	"PathError":           symPassthrough,
	"PathListSeparator":   symPassthrough,
	"PathSeparator":       symPassthrough,
	"ProcAttr":            symPassthrough,
	"Process":             symPassthrough,
	"ProcessState":        symPassthrough,
	"SEEK_CUR":            symPassthrough,
	"SEEK_END":            symPassthrough,
	"SEEK_SET":            symPassthrough,
	"Setenv":              symPassthrough,
	"Signal":              symPassthrough,
	"StartProcess":        symPassthrough,
	"Stderr":              symPassthrough,
	"Stdin":               symPassthrough,
	"Stdout":              symPassthrough,
	"SyscallError":        symPassthrough,
	"TempDir":             symPassthrough,
	"Unsetenv":            symPassthrough,
	"UserCacheDir":        symPassthrough,
	"UserConfigDir":       symPassthrough,
	"UserHomeDir":         symPassthrough,
}

// timeSymbolPolicy classifies every exported symbol in Go 1.27's stdlib time package.
// Verified exhaustively by TestClosedWorldStdlibClassification.
var timeSymbolPolicy = map[string]symbolAction{
	// Rewritten to github.com/ironpark/homun/inject/time.
	"After":     symRewrite,
	"AfterFunc": symRewrite,
	"NewTicker": symRewrite,
	"NewTimer":  symRewrite,
	"Now":       symRewrite,
	"Since":     symRewrite,
	"Sleep":     symRewrite,
	"Tick":      symRewrite,
	"Ticker":    symRewrite,
	"Timer":     symRewrite,
	"Until":     symRewrite,

	// Safe passthrough constants, pure value types, and parsing/timezone helpers.
	"ANSIC":                  symPassthrough,
	"April":                  symPassthrough,
	"August":                 symPassthrough,
	"Date":                   symPassthrough,
	"DateOnly":               symPassthrough,
	"DateTime":               symPassthrough,
	"December":               symPassthrough,
	"Duration":               symPassthrough,
	"February":               symPassthrough,
	"FixedZone":              symPassthrough,
	"Friday":                 symPassthrough,
	"Hour":                   symPassthrough,
	"January":                symPassthrough,
	"July":                   symPassthrough,
	"June":                   symPassthrough,
	"Kitchen":                symPassthrough,
	"Layout":                 symPassthrough,
	"LoadLocation":           symPassthrough,
	"LoadLocationFromTZData": symPassthrough,
	"Local":                  symPassthrough,
	"Location":               symPassthrough,
	"March":                  symPassthrough,
	"May":                    symPassthrough,
	"Microsecond":            symPassthrough,
	"Millisecond":            symPassthrough,
	"Minute":                 symPassthrough,
	"Monday":                 symPassthrough,
	"Month":                  symPassthrough,
	"Nanosecond":             symPassthrough,
	"November":               symPassthrough,
	"October":                symPassthrough,
	"Parse":                  symPassthrough,
	"ParseDuration":          symPassthrough,
	"ParseError":             symPassthrough,
	"ParseInLocation":        symPassthrough,
	"RFC1123":                symPassthrough,
	"RFC1123Z":               symPassthrough,
	"RFC3339":                symPassthrough,
	"RFC3339Nano":            symPassthrough,
	"RFC822":                 symPassthrough,
	"RFC822Z":                symPassthrough,
	"RFC850":                 symPassthrough,
	"RubyDate":               symPassthrough,
	"Saturday":               symPassthrough,
	"Second":                 symPassthrough,
	"September":              symPassthrough,
	"Stamp":                  symPassthrough,
	"StampMicro":             symPassthrough,
	"StampMilli":             symPassthrough,
	"StampNano":              symPassthrough,
	"Sunday":                 symPassthrough,
	"Thursday":               symPassthrough,
	"Time":                   symPassthrough,
	"TimeOnly":               symPassthrough,
	"Tuesday":                symPassthrough,
	"UTC":                    symPassthrough,
	"Unix":                   symPassthrough,
	"UnixDate":               symPassthrough,
	"UnixMicro":              symPassthrough,
	"UnixMilli":              symPassthrough,
	"Wednesday":              symPassthrough,
	"Weekday":                symPassthrough,
}

// filepathSymbolPolicy classifies every exported symbol in Go 1.27's stdlib path/filepath package.
// Verified exhaustively by TestClosedWorldStdlibClassification.
var filepathSymbolPolicy = map[string]symbolAction{
	// Rewritten to github.com/ironpark/homun/inject/path/filepath.
	"Walk":    symRewrite,
	"WalkDir": symRewrite,

	// Unsupported host-filesystem operations that would silently bypass sim.Disk.
	"EvalSymlinks": symUnsupported,
	"Glob":         symUnsupported,

	// Safe passthrough constants, sentinels, pure lexical helpers, and callback types.
	"Abs":           symPassthrough,
	"Base":          symPassthrough,
	"Clean":         symPassthrough,
	"Dir":           symPassthrough,
	"ErrBadPattern": symPassthrough,
	"Ext":           symPassthrough,
	"FromSlash":     symPassthrough,
	"HasPrefix":     symPassthrough,
	"IsAbs":         symPassthrough,
	"IsLocal":       symPassthrough,
	"Join":          symPassthrough,
	"ListSeparator": symPassthrough,
	"Localize":      symPassthrough,
	"Match":         symPassthrough,
	"Rel":           symPassthrough,
	"Separator":     symPassthrough,
	"SkipAll":       symPassthrough,
	"SkipDir":       symPassthrough,
	"Split":         symPassthrough,
	"SplitList":     symPassthrough,
	"ToSlash":       symPassthrough,
	"VolumeName":    symPassthrough,
	"WalkFunc":      symPassthrough,
}

// osBypassPackages lists non-os stdlib filesystem helpers that bypass sim.Disk when InjectOS is active.
var osBypassPackages = map[string]map[string]bool{
	"crypto/tls": {
		"LoadX509KeyPair": true,
	},
	"io/ioutil": {
		"ReadDir":   true,
		"ReadFile":  true,
		"TempDir":   true,
		"TempFile":  true,
		"WriteFile": true,
	},
	"net/http": {
		"Dir":               true,
		"ListenAndServeTLS": true,
		"ServeFile":         true,
		"ServeTLS":          true,
	},
	"os/exec": {
		"Command":        true,
		"CommandContext": true,
		"LookPath":       true,
	},
}

// osBypassMethods lists stdlib methods that bypass sim.Disk by reading files directly from
// the host OS filesystem when InjectOS is active.
// Keys are "<pkgpath>.<TypeName>" (receiver pointer stripped).
var osBypassMethods = map[string]map[string]bool{
	"net/http.Server": {
		"ListenAndServeTLS": true,
		"ServeTLS":          true,
	},
}

// syncSymbolPolicy classifies every exported symbol in Go 1.27's stdlib sync package.
// Verified exhaustively by TestClosedWorldStdlibClassification.
var syncSymbolPolicy = map[string]symbolAction{
	// Rewritten to github.com/ironpark/homun/inject/sync (type aliases to sched.*).
	"Cond":       symRewrite,
	"Map":        symRewrite,
	"Mutex":      symRewrite,
	"NewCond":    symRewrite,
	"Once":       symRewrite,
	"OnceFunc":   symRewrite,
	"OnceValue":  symRewrite,
	"OnceValues": symRewrite,
	"Pool":       symRewrite,
	"RWMutex":    symRewrite,
	"WaitGroup":  symRewrite,

	// Passthrough: Locker is a pure interface.
	"Locker": symPassthrough,
}

// randV2SymbolPolicy classifies every exported symbol in Go 1.27's stdlib math/rand/v2 package.
// Verified exhaustively by TestClosedWorldStdlibClassification.
var randV2SymbolPolicy = map[string]symbolAction{
	// Rewritten to github.com/ironpark/homun/inject/math/rand/v2 (19 top-level funcs).
	"ExpFloat64":  symRewrite,
	"Float32":     symRewrite,
	"Float64":     symRewrite,
	"Int":         symRewrite,
	"Int32":       symRewrite,
	"Int32N":      symRewrite,
	"Int64":       symRewrite,
	"Int64N":      symRewrite,
	"IntN":        symRewrite,
	"N":           symRewrite,
	"NormFloat64": symRewrite,
	"Perm":        symRewrite,
	"Shuffle":     symRewrite,
	"Uint":        symRewrite,
	"Uint32":      symRewrite,
	"Uint32N":     symRewrite,
	"Uint64":      symRewrite,
	"Uint64N":     symRewrite,
	"UintN":       symRewrite,

	// Safe passthrough: explicitly seeded PRNG types & constructors (9 symbols).
	"ChaCha8":    symPassthrough,
	"New":        symPassthrough,
	"NewChaCha8": symPassthrough,
	"NewPCG":     symPassthrough,
	"NewZipf":    symPassthrough,
	"PCG":        symPassthrough,
	"Rand":       symPassthrough,
	"Source":     symPassthrough,
	"Zipf":       symPassthrough,
}

// randV1SymbolPolicy classifies every exported symbol in Go 1.27's stdlib math/rand package.
// Verified exhaustively by TestClosedWorldStdlibClassification.
var randV1SymbolPolicy = map[string]symbolAction{
	// Rewritten to github.com/ironpark/homun/inject/math/rand (16 top-level funcs).
	"ExpFloat64":  symRewrite,
	"Float32":     symRewrite,
	"Float64":     symRewrite,
	"Int":         symRewrite,
	"Int31":       symRewrite,
	"Int31n":      symRewrite,
	"Int63":       symRewrite,
	"Int63n":      symRewrite,
	"Intn":        symRewrite,
	"NormFloat64": symRewrite,
	"Perm":        symRewrite,
	"Read":        symRewrite,
	"Seed":        symRewrite,
	"Shuffle":     symRewrite,
	"Uint32":      symRewrite,
	"Uint64":      symRewrite,

	// Safe passthrough: explicitly seeded PRNG types & constructors (7 symbols).
	"New":       symPassthrough,
	"NewSource": symPassthrough,
	"NewZipf":   symPassthrough,
	"Rand":      symPassthrough,
	"Source":    symPassthrough,
	"Source64":  symPassthrough,
	"Zipf":      symPassthrough,
}

// netSymbolPolicy classifies every exported symbol in Go 1.27's stdlib net package.
// Verified exhaustively by TestClosedWorldStdlibClassification.
var netSymbolPolicy = map[string]symbolAction{
	// Rewritten to github.com/ironpark/homun/inject/net (5 symbols).
	"Dial":         symRewrite,
	"DialTimeout":  symRewrite,
	"Dialer":       symRewrite,
	"Listen":       symRewrite,
	"ListenConfig": symRewrite,

	// Unsupported host socket constructors, concrete socket types, DNS resolvers, and NIC queries.
	"DefaultResolver":    symUnsupported,
	"DialIP":             symUnsupported,
	"DialTCP":            symUnsupported,
	"DialUDP":            symUnsupported,
	"DialUnix":           symUnsupported,
	"FileConn":           symUnsupported,
	"FileListener":       symUnsupported,
	"FilePacketConn":     symUnsupported,
	"IPConn":             symUnsupported,
	"InterfaceAddrs":     symUnsupported,
	"InterfaceByIndex":   symUnsupported,
	"InterfaceByName":    symUnsupported,
	"Interfaces":         symUnsupported,
	"ListenIP":           symUnsupported,
	"ListenMulticastUDP": symUnsupported,
	"ListenPacket":       symUnsupported,
	"ListenTCP":          symUnsupported,
	"ListenUDP":          symUnsupported,
	"ListenUnix":         symUnsupported,
	"ListenUnixgram":     symUnsupported,
	"LookupAddr":         symUnsupported,
	"LookupCNAME":        symUnsupported,
	"LookupHost":         symUnsupported,
	"LookupIP":           symUnsupported,
	"LookupMX":           symUnsupported,
	"LookupNS":           symUnsupported,
	"LookupPort":         symUnsupported,
	"LookupSRV":          symUnsupported,
	"LookupTXT":          symUnsupported,
	"ResolveIPAddr":      symUnsupported,
	"ResolveTCPAddr":     symUnsupported,
	"ResolveUDPAddr":     symUnsupported,
	"ResolveUnixAddr":    symUnsupported,
	"Resolver":           symUnsupported,
	"TCPConn":            symUnsupported,
	"TCPListener":        symUnsupported,
	"UDPConn":            symUnsupported,
	"UnixConn":           symUnsupported,
	"UnixListener":       symUnsupported,

	// Safe passthrough: interfaces, pure value types, constants, sentinels, and pure helpers.
	"Addr":                       symPassthrough,
	"AddrError":                  symPassthrough,
	"Buffers":                    symPassthrough,
	"CIDRMask":                   symPassthrough,
	"Conn":                       symPassthrough,
	"DNSConfigError":             symPassthrough,
	"DNSError":                   symPassthrough,
	"ErrClosed":                  symPassthrough,
	"ErrWriteToConnected":        symPassthrough,
	"Error":                      symPassthrough,
	"FlagBroadcast":              symPassthrough,
	"FlagLoopback":               symPassthrough,
	"FlagMulticast":              symPassthrough,
	"FlagPointToPoint":           symPassthrough,
	"FlagRunning":                symPassthrough,
	"FlagUp":                     symPassthrough,
	"Flags":                      symPassthrough,
	"HardwareAddr":               symPassthrough,
	"IP":                         symPassthrough,
	"IPAddr":                     symPassthrough,
	"IPMask":                     symPassthrough,
	"IPNet":                      symPassthrough,
	"IPv4":                       symPassthrough,
	"IPv4Mask":                   symPassthrough,
	"IPv4allrouter":              symPassthrough,
	"IPv4allsys":                 symPassthrough,
	"IPv4bcast":                  symPassthrough,
	"IPv4len":                    symPassthrough,
	"IPv4zero":                   symPassthrough,
	"IPv6interfacelocalallnodes": symPassthrough,
	"IPv6len":                    symPassthrough,
	"IPv6linklocalallnodes":      symPassthrough,
	"IPv6linklocalallrouters":    symPassthrough,
	"IPv6loopback":               symPassthrough,
	"IPv6unspecified":            symPassthrough,
	"IPv6zero":                   symPassthrough,
	"Interface":                  symPassthrough,
	"InvalidAddrError":           symPassthrough,
	"JoinHostPort":               symPassthrough,
	"KeepAliveConfig":            symPassthrough,
	"Listener":                   symPassthrough,
	"MX":                         symPassthrough,
	"NS":                         symPassthrough,
	"OpError":                    symPassthrough,
	"PacketConn":                 symPassthrough,
	"ParseCIDR":                  symPassthrough,
	"ParseError":                 symPassthrough,
	"ParseIP":                    symPassthrough,
	"ParseMAC":                   symPassthrough,
	"Pipe":                       symPassthrough,
	"SRV":                        symPassthrough,
	"SplitHostPort":              symPassthrough,
	"TCPAddr":                    symPassthrough,
	"TCPAddrFromAddrPort":        symPassthrough,
	"UDPAddr":                    symPassthrough,
	"UDPAddrFromAddrPort":        symPassthrough,
	"UnixAddr":                   symPassthrough,
	"UnknownNetworkError":        symPassthrough,
}

// netBypassPackages lists non-net stdlib network helpers that silently dial or listen on
// real host sockets and bypass sim.Transport when InjectNet is active.
var netBypassPackages = map[string]map[string]bool{
	"crypto/tls": {
		"Dial":           true,
		"DialWithDialer": true,
		"Dialer":         true,
		"Listen":         true,
	},
	"net/http": {
		"Get":               true,
		"Head":              true,
		"Post":              true,
		"PostForm":          true,
		"ListenAndServe":    true,
		"ListenAndServeTLS": true,
	},
	"net/smtp": {
		"Dial":     true,
		"SendMail": true,
	},
	"net/rpc": {
		"Dial":         true,
		"DialHTTP":     true,
		"DialHTTPPath": true,
	},
}

// netBypassMethods lists stdlib methods that unconditionally dial or listen on real host
// sockets and bypass sim.Transport when InjectNet is active.
// Keys are "<pkgpath>.<TypeName>" (receiver pointer stripped).
var netBypassMethods = map[string]map[string]bool{
	"crypto/tls.Dialer": {
		"Dial":        true,
		"DialContext": true,
	},
	"net/http.Server": {
		"ListenAndServe":    true,
		"ListenAndServeTLS": true,
	},
}

// randBypassPackages lists non-math/rand stdlib CSPRNG helpers that bypass deterministic RNG
// when InjectRand is active.
var randBypassPackages = map[string]map[string]bool{
	"crypto/rand": {
		"Int":   true,
		"Prime": true,
		"Read":  true,
		"Text":  true,
	},
}
