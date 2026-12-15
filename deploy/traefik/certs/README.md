# TLS certificates

Put the certificate for `C2_PUBLIC_HOST` here as `c2.crt` (full chain) and
`c2.key`. Both files are git-ignored.

DJI Pilot 2 documents support for certificates issued by GoDaddy only, so a
certificate from an internal CA may be rejected. The week-1 spike tests:

1. a public-CA certificate on a real domain that resolves to the server
   inside the closed network, and
2. plain `http://` / `tcp://` inside a closed VLAN with the field link
   encrypted by the router's VPN.

Use the result of that test before the first field deployment.
