package httpxtest

import (
	"net"
	"os"
	"syscall"
)

// BrokenConnection is what net/http says when a connection breaks. The server's address is in
// it, and that of this PC.
func BrokenConnection() error {
	return &net.OpError{Op: "read", Net: "tcp",
		Source: &net.TCPAddr{IP: net.IPv4(192, 168, 1, 5), Port: 50234},
		Addr:   &net.TCPAddr{IP: net.IPv4(142, 250, 74, 46), Port: 443},
		Err:    os.NewSyscallError("read", syscall.ECONNRESET)}
}

// NoSuchName is what net/http says when a name cannot be looked up. Its text can have the two
// addresses of that request in it.
func NoSuchName() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{
		Err:  "read udp 192.168.1.5:50234->192.168.1.1:53: i/o timeout",
		Name: "www.youtube.com", Server: "192.168.1.1:53", IsTimeout: true}}
}
