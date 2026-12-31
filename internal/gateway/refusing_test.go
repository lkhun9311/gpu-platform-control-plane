package gateway

// refusingURL is an address that refuses connections, so a request sent there fails and may fall back.
// Closing a test server frees its port, and the next server a test starts can be given it.
// The port here is outside the range the kernel hands out, so no server of a test gets it.
const refusingURL = "http://127.0.0.1:1"
