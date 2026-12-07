#!/usr/bin/env python3
"""Writes the auth golden-corpus inputs (*.json, signed.json) and the openssl keys of keys/ (only when missing).

Run from anywhere: python3 gen_cases.py. Then build the signed fixtures and the goldens with the Rust binary
(see auth_golden_test.go).
"""

import base64
import json
import os
import subprocess

HERE = os.path.dirname(os.path.abspath(__file__))
KEYS = os.path.join(HERE, "keys")

ALLOWED = "192.0.2.10"
OTHER = "198.51.100.7"
V6 = "2001:db8::25"
SPF = "v=spf1 ip4:192.0.2.10 -all"
REJECT = "v=DMARC1; p=reject"


def msg(body="hi", frm="Ann <ann@example.com>", extra="", subject="Hello"):
    return (
        f"From: {frm}\r\nTo: support@orbit.test\r\nSubject: {subject}\r\n"
        f"Date: Thu, 22 Oct 2026 10:00:00 +0000\r\nMessage-ID: <1@example.com>\r\n{extra}\r\n{body}\r\n"
    )


# ---------------------------------------------------------------- keys made with openssl


def openssl_key(name, *args):
    path = os.path.join(KEYS, f"{name}.pk8")
    if os.path.exists(path):
        return
    pem = subprocess.run(["openssl", "genpkey", *args], check=True, capture_output=True).stdout
    der = subprocess.run(["openssl", "pkcs8", "-topk8", "-nocrypt", "-outform", "DER"], input=pem,
                         check=True, capture_output=True).stdout
    pub = subprocess.run(["openssl", "pkey", "-pubout", "-outform", "DER"], input=pem, check=True,
                         capture_output=True).stdout
    with open(path, "w") as f:
        f.write(base64.b64encode(der).decode())
    with open(os.path.join(KEYS, f"{name}.pub"), "w") as f:
        f.write(base64.b64encode(pub).decode())


def key_text(name, ext):
    with open(os.path.join(KEYS, f"{name}.{ext}")) as f:
        return f.read().strip()


os.makedirs(KEYS, exist_ok=True)
openssl_key("rsa1024", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:1024")
openssl_key("rsa512", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:512")
openssl_key("rsa3072", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:3072")
openssl_key("rsa4096", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:4096")
openssl_key("rsa2047", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2047")
openssl_key("rsa_e3", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048", "-pkeyopt", "rsa_keygen_pubexp:3")
openssl_key("ec256", "-algorithm", "EC", "-pkeyopt", "ec_paramgen_curve:P-256")
openssl_key("ed_ossl", "-algorithm", "ED25519")


def write(name, kind, cases):
    names = [c["name"] for c in cases]
    assert len(names) == len(set(names)), f"duplicate case in {name}"
    with open(os.path.join(HERE, f"{name}.json"), "w") as f:
        json.dump({"kind": kind, "cases": cases}, f, indent=1, ensure_ascii=False)
        f.write("\n")


# ---------------------------------------------------------------- signed fixtures (signed by the Rust binary)

BODY = "Hello BODYTOKEN  world \t\r\n\r\nsecond line\r\n\r\n\r\n"
STD = ["From", "To", "Subject", "Date", "Message-ID"]
signed = []


def sign(name, raw=None, key="rsa", domain="example.com", selector="s1", headers=STD, **opts):
    spec = {"name": name, "key": key, "domain": domain, "selector": selector, "headers": headers, **opts}
    if raw is not None:
        spec["raw"] = raw
    signed.append(spec)


sign("ed_basic", msg(BODY), key="ed25519")
sign("rsa_basic", msg(BODY))
sign("rsa_simple", msg(BODY), canon="simple/simple")
sign("rsa_relaxed_simple", msg(BODY), canon="relaxed/simple")
sign("rsa_simple_relaxed", msg(BODY), canon="simple/relaxed")
sign("rsa_l", msg(BODY), body_length=True)
sign("rsa_expired", msg(BODY), expiration=1, sleep=2)
sign("rsa_future", msg(BODY), expiration=315360000)
sign("rsa_auid", msg(BODY), auid="ann@example.com")
sign("rsa_auid_sub", msg(BODY), auid="@mail.example.com")
sign("rsa_auid_other", msg(BODY), auid="ann@other.example")
sign("rsa_atps", msg(BODY), domain="esp.example", atps="example.com")
sign("rsa_atps_sha256", msg(BODY), domain="esp.example", atps="example.com", atpsh="sha256")
sign("rsa_atps_other", msg(BODY), domain="esp.example", atps="other.example")
sign("rsa_esp", msg(BODY), domain="esp.example")
sign("rsa_sub_d", msg(BODY), domain="mail.example.com")
sign("rsa_sub_from", msg(BODY, frm="Ann <ann@mail.example.com>"))
sign("rsa_oversign", msg(BODY), headers=["From", "From", "To", "Cc", "Subject", "Reply-To", "MIME-Version"])
sign("rsa_upper_d", msg(BODY), domain="EXAMPLE.COM", selector="S1")
sign("rsa_empty_body", msg(""))
sign("rsa_simple_empty", msg(""), canon="simple/simple")
sign("rsa_lf", msg(BODY).replace("\r\n", "\n"))
sign("rsa_lf_simple", msg(BODY).replace("\r\n", "\n"), canon="simple/simple")
sign("rsa_two_from", msg(BODY, extra="From: Bob <bob@other.example>\r\n"))
sign("rsa_folded", "From: Ann\r\n <ann@example.com>\r\nTo:   support@orbit.test ,\r\n\tother@orbit.test\r\n"
     "Subject:  Hello   there \r\n\r\n" + BODY)
sign("rsa_b_example", msg(BODY), key="rsa_b", selector="s2")
sign("multi_ed_esp", base_signed="ed_basic", key="rsa_b", domain="esp.example", selector="s2", headers=STD)
sign("multi_rsa_rsa", base_signed="rsa_basic", key="rsa_b", selector="s2", headers=STD)
sign("multi_esp_then_ex", base_signed="rsa_esp", key="ed25519", selector="ed", headers=STD)
sign("rsa_sub_d_both", msg(BODY, frm="Ann <ann@mail.example.com>"), domain="mail.example.com")

with open(os.path.join(HERE, "signed.json"), "w") as f:
    json.dump(signed, f, indent=1)
    f.write("\n")

RSA_KEY = "v=DKIM1; k=rsa; p={rsa}"
RSA_B_KEY = "v=DKIM1; k=rsa; p={rsa_b}"
ED_KEY = "v=DKIM1; k=ed25519; p={ed25519}"


def check(name, dns, ip=ALLOWED, mail_from="ann@example.com", **rest):
    case = {"name": name, "dns": dns, "ip": ip, "mail_from": mail_from}
    case.update(rest)
    if "raw" not in case and "eml" not in case and "raw_b64" not in case:
        case["raw"] = msg()
    return case


# ---------------------------------------------------------------- Rust tests (tests/auth.rs)

rust = []
rust += [
    check("spf_passes_for_an_allowed_ip", [["txt", "example.com", SPF]]),
    check("spf_fails_for_another_ip", [["txt", "example.com", SPF]], ip=OTHER),
    check("null_sender_checks_the_helo_name", [["txt", "mail.example.com", SPF]], mail_from=None),
    check("spf_follows_mx", [["txt", "example.com", "v=spf1 mx a:out.example.com -all"],
                             ["mx", "example.com", 10, "mx.example.com"], ["a", "mx.example.com", ALLOWED],
                             ["aaaa", "out.example.com", V6], ["a", "out.example.com", "192.0.2.25"]]),
    check("spf_follows_a", [["txt", "example.com", "v=spf1 mx a:out.example.com -all"],
                            ["mx", "example.com", 10, "mx.example.com"], ["a", "mx.example.com", ALLOWED],
                            ["aaaa", "out.example.com", V6], ["a", "out.example.com", "192.0.2.25"]],
          ip="192.0.2.25"),
    check("spf_follows_aaaa", [["txt", "example.com", "v=spf1 mx a:out.example.com -all"],
                               ["mx", "example.com", 10, "mx.example.com"], ["a", "mx.example.com", ALLOWED],
                               ["aaaa", "out.example.com", V6], ["a", "out.example.com", "192.0.2.25"]], ip=V6),
    check("no_spf_record_is_none", []),
    check("dkim_passes_and_aligns_dmarc", [["txt", "example.com", SPF], ["txt", "s1._domainkey.example.com", ED_KEY],
                                           ["txt", "_dmarc.example.com", REJECT]], ip=OTHER, eml="signed/ed_basic.eml"),
    check("dkim_fails_after_a_body_change", [["txt", "example.com", SPF],
                                             ["txt", "s1._domainkey.example.com", ED_KEY],
                                             ["txt", "_dmarc.example.com", REJECT]], ip=OTHER,
          eml="signed/ed_basic.eml", replace=[["BODYTOKEN", "CHANGED"]]),
    check("dkim_fails_after_a_signed_header_change", [["txt", "s1._domainkey.example.com", ED_KEY]], ip=OTHER,
          eml="signed/ed_basic.eml", replace=[["Subject: Hello", "Subject: Changed"]]),
    check("dmarc_reject_fails_without_aligned_pass", [["txt", "example.com", SPF], ["txt", "_dmarc.example.com", REJECT]],
          ip=OTHER),
    check("dmarc_spf_pass_from_another_domain_is_not_aligned",
          [["txt", "bounce.example.net", SPF], ["txt", "_dmarc.example.com", "v=DMARC1; p=quarantine"]],
          mail_from="b@bounce.example.net"),
    check("dmarc_passes_on_aligned_spf", [["txt", "example.com", SPF], ["txt", "_dmarc.example.com", REJECT]]),
    check("dns_timeout_is_a_temporary_error", [["temp", "example.com"], ["txt", "_dmarc.example.com", REJECT]]),
    check("dmarc_lookup_timeout_is_a_temporary_error", [["txt", "example.com", SPF], ["temp", "_dmarc.example.com"]],
          ip=OTHER),
    check("unlisted_names_fail_fast_without_the_network",
          [["txt", "example.com", "v=spf1 a:mx.unlisted.example -all"]]),
    check("spf_temp_error_does_not_defer_a_dmarc_pass",
          [["temp", "example.com"], ["txt", "s1._domainkey.example.com", ED_KEY],
           ["txt", "_dmarc.example.com", REJECT]], eml="signed/ed_basic.eml"),
    check("provider_spf_pass_aligns_dmarc_without_dkim", [["txt", "_dmarc.example.com", REJECT]], relayed=True,
          provider_spf={"verdict": "pass", "domain": "example.com"}),
    check("provider_spf_none_and_no_dkim_fails_dmarc", [["txt", "_dmarc.example.com", REJECT]], relayed=True,
          provider_spf=None),
    check("dkim_still_checked_by_orbit", [["txt", "s1._domainkey.example.com", ED_KEY],
                                          ["txt", "_dmarc.example.com", REJECT]], relayed=True, provider_spf=None,
          eml="signed/ed_basic.eml", replace=[["BODYTOKEN", "CHANGED"]]),
]
write("rust_tests", "check", rust)

# ---------------------------------------------------------------- SPF

spf = []


def spf_case(name, record, ip=ALLOWED, extra=(), **rest):
    dns = [["txt", "example.com", record]] if record is not None else []
    spf.append(check("spf_" + name, dns + list(extra), ip=ip, **rest))


for q, word in [("", "plus_default"), ("+", "plus"), ("-", "minus"), ("~", "tilde"), ("?", "question")]:
    spf_case(f"all_{word}", f"v=spf1 {q}all")
    spf_case(f"ip4_{word}_match", f"v=spf1 {q}ip4:192.0.2.10 -all")
    spf_case(f"ip4_{word}_nomatch", f"v=spf1 {q}ip4:192.0.2.11 ~all")
spf_case("empty_record", "v=spf1")
spf_case("empty_record_trailing_space", "v=spf1   ")
spf_case("uppercase", "V=SPF1 IP4:192.0.2.10 -ALL")
spf_case("not_spf", "v=spf10 -all")
spf_case("not_spf_text", "hello world")
spf_case("cidr_24", "v=spf1 ip4:192.0.2.0/24 -all")
spf_case("cidr_0", "v=spf1 ip4:0.0.0.0/0 -all", ip=OTHER)
spf_case("cidr_32_other", "v=spf1 ip4:192.0.2.11/32 -all")
spf_case("cidr_31", "v=spf1 ip4:192.0.2.11/31 -all")
spf_case("cidr_33", "v=spf1 ip4:192.0.2.10/33 -all")
spf_case("cidr_bad", "v=spf1 ip4:192.0.2.10/x -all")
spf_case("ip4_bad", "v=spf1 ip4:300.0.2.10 -all")
spf_case("ip4_short", "v=spf1 ip4:192.0.2 -all")
spf_case("ip4_leading_zero", "v=spf1 ip4:192.0.02.010 -all")
spf_case("ip6_match", "v=spf1 ip6:2001:db8::/32 -all", ip=V6)
spf_case("ip6_exact", "v=spf1 ip6:2001:db8::25 -all", ip=V6)
spf_case("ip6_full", "v=spf1 ip6:2001:0db8:0000:0000:0000:0000:0000:0025/128 -all", ip=V6)
spf_case("ip6_nomatch", "v=spf1 ip6:2001:db9::/32 -all", ip=V6)
spf_case("ip6_v4_client", "v=spf1 ip6:::/0 -all")
spf_case("ip4_v6_client", "v=spf1 ip4:0.0.0.0/0 -all", ip=V6)
spf_case("ip4_mapped_client", "v=spf1 ip4:192.0.2.10 -all", ip="::ffff:192.0.2.10")
spf_case("ip6_mapped_client", "v=spf1 ip6:::ffff:192.0.2.0/120 -all", ip="::ffff:192.0.2.10")
spf_case("ip6_cidr_129", "v=spf1 ip6:2001:db8::/129 -all", ip=V6)
spf_case("ip6_embedded_v4", "v=spf1 ip6:::ffff:192.0.2.10 -all", ip="::ffff:192.0.2.10")
spf_case("ip6_bad", "v=spf1 ip6:2001:db8:::1 -all", ip=V6)
spf_case("a_match", "v=spf1 a -all", extra=[["a", "example.com", ALLOWED]])
spf_case("a_nomatch", "v=spf1 a -all", extra=[["a", "example.com", "192.0.2.99"]])
spf_case("a_cidr", "v=spf1 a/24 -all", extra=[["a", "example.com", "192.0.2.99"]])
spf_case("a_dual_cidr_v6", "v=spf1 a/24//64 -all", ip=V6, extra=[["aaaa", "example.com", "2001:db8::1"]])
spf_case("a_v6_only_cidr", "v=spf1 a//64 -all", ip=V6, extra=[["aaaa", "example.com", "2001:db8::1"]])
spf_case("a_domain", "v=spf1 a:out.example.net -all", extra=[["a", "out.example.net", ALLOWED]])
spf_case("a_domain_cidr", "v=spf1 a:out.example.net/30 -all", extra=[["a", "out.example.net", "192.0.2.9"]])
spf_case("a_unknown_name", "v=spf1 a:unknown.example.net -all")
spf_case("a_empty_set", "v=spf1 a:void.example.net -all", extra=[["mx", "void.example.net", 10, "x.example.net"]])
spf_case("a_v6_client_v4_records", "v=spf1 a -all", ip=V6, extra=[["a", "example.com", ALLOWED]])
spf_case("a_multiple", "v=spf1 a -all", extra=[["a", "example.com", "192.0.2.1"], ["a", "example.com", ALLOWED]])
spf_case("a_trailing_dot", "v=spf1 a:out.example.net. -all", extra=[["a", "out.example.net", ALLOWED]])
spf_case("a_bad_cidr", "v=spf1 a/40 -all", extra=[["a", "example.com", ALLOWED]])
spf_case("a_mixed_case_name", "v=spf1 a:OUT.Example.NET -all", extra=[["a", "out.example.net", ALLOWED]])
spf_case("mx_match", "v=spf1 mx -all", extra=[["mx", "example.com", 10, "mx1.example.com"],
                                              ["a", "mx1.example.com", ALLOWED]])
spf_case("mx_second", "v=spf1 mx -all", extra=[["mx", "example.com", 10, "mx1.example.com"],
                                               ["mx", "example.com", 20, "mx2.example.com"],
                                               ["a", "mx1.example.com", "192.0.2.1"], ["a", "mx2.example.com", ALLOWED]])
spf_case("mx_cidr", "v=spf1 mx/24 -all", extra=[["mx", "example.com", 10, "mx1.example.com"],
                                                ["a", "mx1.example.com", "192.0.2.200"]])
spf_case("mx_unknown_exchange", "v=spf1 mx -all", extra=[["mx", "example.com", 10, "mx1.example.com"]])
spf_case("mx_no_records", "v=spf1 mx -all")
spf_case("mx_empty_set", "v=spf1 mx -all", extra=[["a", "example.com", "192.0.2.1"]])
spf_case("mx_v6", "v=spf1 mx -all", ip=V6, extra=[["mx", "example.com", 10, "mx1.example.com"],
                                                  ["aaaa", "mx1.example.com", V6]])
spf_case("mx_domain", "v=spf1 mx:other.example -all", extra=[["mx", "other.example", 5, "mx.other.example"],
                                                             ["a", "mx.other.example", ALLOWED]])
spf_case("mx_too_many", "v=spf1 mx -all",
         extra=[["mx", "example.com", i, f"mx{i}.example.com"] for i in range(11)] +
               [["a", f"mx{i}.example.com", "192.0.2.1"] for i in range(11)])
spf_case("mx_ten", "v=spf1 mx -all",
         extra=[["mx", "example.com", i, f"mx{i}.example.com"] for i in range(10)] +
               [["a", f"mx{i}.example.com", "192.0.2.1"] for i in range(9)] + [["a", "mx9.example.com", ALLOWED]])
spf_case("ptr", "v=spf1 ptr -all")
spf_case("ptr_domain", "v=spf1 ptr:example.com -all")
spf_case("ptr_then_ip", "v=spf1 ptr ip4:192.0.2.10 -all")
spf_case("exists_match", "v=spf1 exists:%{i}.bl.example -all", extra=[["a", "192.0.2.10.bl.example", "127.0.0.2"]])
spf_case("exists_empty_set", "v=spf1 exists:%{i}.bl.example -all",
         extra=[["mx", "192.0.2.10.bl.example", 1, "x.example"]])
spf_case("exists_unknown", "v=spf1 exists:%{i}.bl.example -all")
spf_case("exists_v6_record", "v=spf1 exists:found.example -all", extra=[["aaaa", "found.example", V6]])
spf_case("exists_no_domain", "v=spf1 exists -all")
spf_case("exists_literal", "v=spf1 exists:found.example -all", extra=[["a", "found.example", "127.0.0.1"]])
spf_case("include_pass", "v=spf1 include:inc.example -all", extra=[["txt", "inc.example", SPF]])
spf_case("include_fail_continues", "v=spf1 include:inc.example ip4:192.0.2.10 -all",
         extra=[["txt", "inc.example", "v=spf1 -all"]])
spf_case("include_softfail_continues", "v=spf1 include:inc.example ~all",
         extra=[["txt", "inc.example", "v=spf1 ~all"]], ip=OTHER)
spf_case("include_neutral", "v=spf1 include:inc.example -all", extra=[["txt", "inc.example", "v=spf1 ?all"]])
spf_case("include_qualifier_minus", "v=spf1 -include:inc.example +all", extra=[["txt", "inc.example", SPF]])
spf_case("include_qualifier_tilde", "v=spf1 ~include:inc.example +all", extra=[["txt", "inc.example", SPF]])
spf_case("include_qualifier_question", "v=spf1 ?include:inc.example -all", extra=[["txt", "inc.example", SPF]])
spf_case("include_missing", "v=spf1 include:missing.example -all")
spf_case("include_temp", "v=spf1 include:inc.example -all", extra=[["temp", "inc.example"]])
spf_case("include_permerror", "v=spf1 include:inc.example -all", extra=[["txt", "inc.example", "v=spf1 bogus"]])
spf_case("include_not_spf", "v=spf1 include:inc.example -all", extra=[["txt", "inc.example", "hello"]])
spf_case("include_no_domain", "v=spf1 include -all")
spf_case("include_nested", "v=spf1 include:a.example -all",
         extra=[["txt", "a.example", "v=spf1 include:b.example -all"], ["txt", "b.example", SPF]])
spf_case("include_nested_fail", "v=spf1 include:a.example ip4:192.0.2.10 -all",
         extra=[["txt", "a.example", "v=spf1 include:b.example -all"], ["txt", "b.example", "v=spf1 -all"]])
spf_case("include_then_later_match", "v=spf1 include:a.example a -all",
         extra=[["txt", "a.example", "v=spf1 ip4:10.0.0.1 -all"], ["a", "example.com", ALLOWED]])
spf_case("include_redirect_inside", "v=spf1 include:a.example -all",
         extra=[["txt", "a.example", "v=spf1 redirect=b.example"], ["txt", "b.example", SPF]])
spf_case("include_self_loop", "v=spf1 include:example.com -all")
spf_case("redirect", "v=spf1 redirect=other.example", extra=[["txt", "other.example", SPF]])
spf_case("redirect_fail", "v=spf1 redirect=other.example", ip=OTHER, extra=[["txt", "other.example", SPF]])
spf_case("redirect_ignored_with_all", "v=spf1 -all redirect=other.example", extra=[["txt", "other.example", SPF]])
spf_case("redirect_after_match", "v=spf1 ip4:192.0.2.10 redirect=other.example",
         extra=[["txt", "other.example", "v=spf1 -all"]])
spf_case("redirect_missing", "v=spf1 redirect=missing.example")
spf_case("redirect_temp", "v=spf1 redirect=other.example", extra=[["temp", "other.example"]])
spf_case("redirect_not_spf", "v=spf1 redirect=other.example", extra=[["txt", "other.example", "hello"]])
spf_case("redirect_loop", "v=spf1 redirect=example.com")
spf_case("redirect_twice", "v=spf1 redirect=a.example redirect=b.example", extra=[["txt", "a.example", SPF]])
spf_case("redirect_macro", "v=spf1 redirect=_spf.%{d}", extra=[["txt", "_spf.example.com", SPF]])
spf_case("redirect_chain", "v=spf1 redirect=a.example",
         extra=[["txt", "a.example", "v=spf1 redirect=b.example"], ["txt", "b.example", "v=spf1 ~all"]], ip=OTHER)
spf_case("exp_ignored", "v=spf1 -all exp=explain.example", extra=[["txt", "explain.example", "denied %{i}"]])
spf_case("exp_twice", "v=spf1 -all exp=a.example exp=b.example")
spf_case("unknown_modifier", "v=spf1 foo=bar ip4:192.0.2.10 -all")
spf_case("unknown_modifier_macro", "v=spf1 foo=%{d}.bar ip4:192.0.2.10 -all")
spf_case("unknown_mechanism", "v=spf1 foo ip4:192.0.2.10 -all")
spf_case("unknown_mechanism_colon", "v=spf1 foo:bar ip4:192.0.2.10 -all")
spf_case("ra_rp_rr", "v=spf1 ip4:192.0.2.10 ra=postmaster rp=100 rr=all -all")
spf_case("double_space", "v=spf1  ip4:192.0.2.10   -all")
spf_case("tab_separator", "v=spf1\tip4:192.0.2.10 -all")
spf_case("trailing_garbage", "v=spf1 -all garbage")
spf_case("all_then_more", "v=spf1 -all ip4:192.0.2.10")
spf_case("bad_qualifier", "v=spf1 *all")
spf_case("too_many_includes",
         "v=spf1 " + " ".join(f"include:i{i}.example" for i in range(11)) + " ip4:192.0.2.10 -all",
         extra=[["txt", f"i{i}.example", "v=spf1 -all"] for i in range(11)])
spf_case("ten_includes",
         "v=spf1 " + " ".join(f"include:i{i}.example" for i in range(10)) + " ip4:192.0.2.10 -all",
         extra=[["txt", f"i{i}.example", "v=spf1 -all"] for i in range(10)])
spf_case("too_many_a",
         "v=spf1 " + " ".join(f"a:h{i}.example" for i in range(12)) + " ip4:192.0.2.10 -all",
         extra=[["a", f"h{i}.example", "192.0.2.1"] for i in range(12)])
spf_case("void_lookups",
         "v=spf1 " + " ".join(f"a:v{i}.example" for i in range(4)) + " ip4:192.0.2.10 -all",
         extra=[["mx", f"v{i}.example", 1, "x.example"] for i in range(4)])
spf_case("too_many_mixed",
         "v=spf1 a mx exists:e.example include:i.example a:h.example ptr:x.example a:h2.example a:h3.example "
         "a:h4.example a:h5.example a:h6.example ip4:192.0.2.10 -all",
         extra=[["a", "example.com", "192.0.2.1"], ["mx", "example.com", 1, "m.example"],
                ["a", "m.example", "192.0.2.2"], ["a", "e.example", "127.0.0.1"],
                ["txt", "i.example", "v=spf1 -all"]] + [["a", f"h{n}.example", "192.0.2.3"] for n in
                                                         ["", "2", "3", "4", "5", "6"]])
spf_case("temp_spf_record", None, extra=[["temp", "example.com"]])
spf_case("temp_a_lookup", "v=spf1 a:unknown.example -all")
spf_case("temp_mx_lookup", "v=spf1 mx:unknown.example -all")
spf_case("temp_exists_lookup", "v=spf1 exists:unknown.example -all")
spf_case("temp_after_match", "v=spf1 ip4:192.0.2.10 a:unknown.example -all")
spf_case("temp_include_deep", "v=spf1 include:a.example -all",
         extra=[["txt", "a.example", "v=spf1 include:b.example -all"], ["temp", "b.example"]])
# macros (exists: with an A record at the expected expansion)
macro_cases = [
    ("s", "%{s}.m.example", "ann@example.com.m.example"),
    ("l", "%{l}.m.example", "ann.m.example"),
    ("o", "%{o}.m.example", "example.com.m.example"),
    ("d", "%{d}.m.example", "example.com.m.example"),
    ("d2", "%{d2}.m.example", "example.com.m.example"),
    ("d1", "%{d1}.m.example", "com.m.example"),
    ("dr", "%{dr}.m.example", "com.example.m.example"),
    ("d1r", "%{d1r}.m.example", "example.m.example"),
    ("i", "%{i}.m.example", "192.0.2.10.m.example"),
    ("ir", "%{ir}.%{v}._spf.%{d}", "10.2.0.192.in-addr._spf.example.com"),
    ("h", "%{h}.m.example", "mail.example.com.m.example"),
    ("r", "%{r}.m.example", "unknown.m.example"),
    ("p", "%{p}.m.example", "unknown.m.example"),
    ("upper_l", "%{L}.m.example", "ann.m.example"),
    ("escapes", "x%%y%_z%-w.m.example", "x%y z%20w.m.example"),
    ("l_delim", "%{l-}.m.example", "ann.m.example"),
    ("zero_parts", "%{d0}.m.example", "example.com.m.example"),
    ("bad_letter", "%{z}.m.example", "z.m.example"),
    ("unterminated", "%{d.m.example", "d.m.example"),
    ("trailing_percent", "m.example%", "m.example"),
    ("dot_delim", "%{d1.}.m.example", "com.m.example"),
]
for name, macro, expansion in macro_cases:
    spf_case(f"macro_{name}", f"v=spf1 exists:{macro} -all", extra=[["a", expansion, "127.0.0.2"]])
spf_case("macro_l_plus", "v=spf1 exists:%{l1r+}.m.example -all", mail_from="a+b@example.com",
         extra=[["a", "a.m.example", "127.0.0.2"], ["a", "b.m.example", "127.0.0.3"]])
spf_case("macro_l_dash_parts", "v=spf1 exists:%{l2-}.m.example -all", mail_from="x-y-z@example.com",
         extra=[["a", "y.z.m.example", "127.0.0.2"]])
spf_case("macro_upper_escape", "v=spf1 exists:%{L}.m.example -all", mail_from="a/b@example.com",
         extra=[["a", "a%2fb.m.example", "127.0.0.2"], ["a", "a%2Fb.m.example", "127.0.0.3"]])
spf_case("macro_v6_i", "v=spf1 exists:%{i}.m.example -all", ip=V6,
         extra=[["a", "2.0.0.1.0.d.b.8.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.2.5.m.example", "127.0.0.2"]])
spf_case("macro_v6_v", "v=spf1 exists:%{v}.m.example -all", ip=V6, extra=[["a", "ip6.m.example", "127.0.0.2"]])
spf_case("macro_long_expansion", "v=spf1 exists:%{s}%{s}%{s}%{s}%{s}%{s}%{s}%{s}%{s}%{s}.m.example -all",
         mail_from="a" * 60 + "@example.com")
spf_case("macro_in_a", "v=spf1 a:%{l}.hosts.example -all", extra=[["a", "ann.hosts.example", ALLOWED]])
spf_case("macro_in_include", "v=spf1 include:%{d2}.inc.example -all", extra=[["txt", "example.com.inc.example", SPF]])
# senders and HELO
spf_case("null_sender", None, mail_from=None, extra=[["txt", "mail.example.com", SPF]])
spf_case("null_sender_helo_dot", None, mail_from=None, helo="mail.example.com.",
         extra=[["txt", "mail.example.com", SPF]])
spf_case("null_sender_helo_fail", None, mail_from=None, ip=OTHER, extra=[["txt", "mail.example.com", SPF]])
spf_case("null_sender_bad_helo", None, mail_from=None, helo="[192.0.2.10]")
spf_case("null_sender_empty_helo", None, mail_from=None, helo="")
spf_case("empty_mail_from", None, mail_from="", extra=[["txt", "mail.example.com", SPF]])
spf_case("mail_from_no_at", None, mail_from="example.com", extra=[["txt", "mail.example.com", SPF]])
spf_case("mail_from_upper", SPF, mail_from="Ann@EXAMPLE.COM")
spf_case("mail_from_two_at", None, mail_from="a@b@example.com", extra=[["txt", "example.com", SPF]])
spf_case("mail_from_bad_label", None, mail_from="ann@-bad-.example", extra=[["txt", "-bad-.example", SPF]])
spf_case("mail_from_empty_label", None, mail_from="ann@a..example")
spf_case("mail_from_long_label", None, mail_from="ann@" + "a" * 64 + ".example")
spf_case("mail_from_single_label", None, mail_from="ann@localhost", extra=[["txt", "localhost", SPF]])
spf_case("mail_from_trailing_dot", None, mail_from="ann@example.com.", extra=[["txt", "example.com", SPF]])
spf_case("mail_from_idn", None, mail_from="ann@bücher.example", extra=[["txt", "bücher.example", SPF]])
spf_case("mail_from_idn_alabel", None, mail_from="ann@bücher.example", extra=[["txt", "xn--bcher-kva.example", SPF]])
spf_case("mail_from_numeric_tld", None, mail_from="ann@example.123", extra=[["txt", "example.123", SPF]])
spf_case("v6_client_ip4_only", SPF, ip=V6)
write("spf", "check", spf)

# ---------------------------------------------------------------- DKIM

dkim = []
DM = [["txt", "_dmarc.example.com", REJECT]]


def dkim_case(name, eml, keys=(("s1._domainkey.example.com", RSA_KEY),), extra=(), ip=OTHER, **rest):
    dns = [["txt", k, v] for k, v in keys] + DM + list(extra)
    dkim.append(check("dkim_" + name, dns, ip=ip, eml=f"signed/{eml}.eml", **rest))


for name in ["rsa_basic", "rsa_simple", "rsa_relaxed_simple", "rsa_simple_relaxed", "rsa_empty_body",
             "rsa_simple_empty", "rsa_lf", "rsa_lf_simple", "rsa_two_from", "rsa_folded", "rsa_oversign",
             "rsa_future", "rsa_auid", "rsa_auid_sub", "rsa_auid_other"]:
    dkim_case(name, name)
    dkim_case(name + "_body_changed", name, replace=[["BODYTOKEN", "CHANGED"]])
    dkim_case(name + "_subject_changed", name, replace=[["Subject: Hello", "Subject: Hellp"]])
dkim_case("ed_basic", "ed_basic", keys=[("s1._domainkey.example.com", ED_KEY)])
dkim_case("ed_wrong_key_type", "ed_basic", keys=[("s1._domainkey.example.com", RSA_KEY)])
dkim_case("rsa_with_ed_key", "rsa_basic", keys=[("s1._domainkey.example.com", ED_KEY)])
dkim_case("rsa_wrong_key", "rsa_basic", keys=[("s1._domainkey.example.com", RSA_B_KEY)])
dkim_case("rsa_no_k", "rsa_basic", keys=[("s1._domainkey.example.com", "p={rsa}")])
dkim_case("rsa_no_v", "rsa_basic", keys=[("s1._domainkey.example.com", "k=rsa; p={rsa}")])
dkim_case("rsa_v_dkim2", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM2; k=rsa; p={rsa}")])
dkim_case("rsa_v_not_first", "rsa_basic", keys=[("s1._domainkey.example.com", "k=rsa; v=DKIM1; p={rsa}")])
dkim_case("rsa_k_unknown", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1; k=dsa; p={rsa}")])
dkim_case("rsa_revoked", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1; k=rsa; p=")])
dkim_case("rsa_missing_p", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1; k=rsa")])
dkim_case("rsa_bad_base64", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1; k=rsa; p=!!!notbase64")])
dkim_case("rsa_truncated_key", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1; k=rsa; p=MIIBIjANBgkq")])
dkim_case("rsa_spaced_key", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1; k=rsa; p={rsa_spaced}")])
dkim_case("rsa_key_t_y", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1; t=y; k=rsa; p={rsa}")])
dkim_case("rsa_key_t_s", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1; t=s; k=rsa; p={rsa}")])
dkim_case("rsa_key_t_s_auid_sub", "rsa_auid_sub",
          keys=[("s1._domainkey.example.com", "v=DKIM1; t=s; k=rsa; p={rsa}")])
dkim_case("rsa_key_t_s_auid", "rsa_auid", keys=[("s1._domainkey.example.com", "v=DKIM1; t=s; k=rsa; p={rsa}")])
dkim_case("rsa_key_t_ys", "rsa_auid_sub", keys=[("s1._domainkey.example.com", "v=DKIM1; t=y:s; k=rsa; p={rsa}")])
dkim_case("rsa_key_h_sha1", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1; h=sha1; k=rsa; p={rsa}")])
dkim_case("rsa_key_h_sha256", "rsa_basic",
          keys=[("s1._domainkey.example.com", "v=DKIM1; h=sha1:sha256; k=rsa; p={rsa}")])
dkim_case("rsa_key_s_email", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1; s=email; k=rsa; p={rsa}")])
dkim_case("rsa_key_s_other", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1; s=other; k=rsa; p={rsa}")])
dkim_case("rsa_key_n_notes", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1; n=hi there; p={rsa}")])
dkim_case("rsa_key_garbage", "rsa_basic", keys=[("s1._domainkey.example.com", "hello")])
dkim_case("rsa_key_spf_text", "rsa_basic", keys=[("s1._domainkey.example.com", "v=spf1 -all")])
dkim_case("rsa_key_uppercase", "rsa_basic", keys=[("s1._domainkey.example.com", "V=DKIM1; K=RSA; P={rsa}")])
dkim_case("rsa_key_no_spaces", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1;k=rsa;p={rsa}")])
dkim_case("rsa_key_1024", "rsa_basic",
          keys=[("s1._domainkey.example.com", "v=DKIM1; k=rsa; p=" + key_text("rsa1024", "pub"))])
dkim_case("rsa_key_512", "rsa_basic",
          keys=[("s1._domainkey.example.com", "v=DKIM1; k=rsa; p=" + key_text("rsa512", "pub"))])
dkim_case("rsa_key_ec", "rsa_basic",
          keys=[("s1._domainkey.example.com", "v=DKIM1; k=rsa; p=" + key_text("ec256", "pub"))])
dkim_case("rsa_key_pkcs1", "rsa_basic", keys=[("s1._domainkey.example.com", "v=DKIM1; k=rsa; p={rsa_pkcs1}")])
dkim_case("ed_key_spki", "ed_basic",
          keys=[("s1._domainkey.example.com", "v=DKIM1; k=ed25519; p=" + key_text("ed_ossl", "pub"))])
dkim_case("key_missing", "rsa_basic", keys=[])
dkim_case("key_temp", "rsa_basic", keys=[], extra=[["temp", "s1._domainkey.example.com"]])
dkim_case("upper_d", "rsa_upper_d")
dkim_case("upper_d_no_key", "rsa_upper_d", keys=[])
dkim_case("expired", "rsa_expired")
dkim_case("length", "rsa_l")
dkim_case("length_appended", "rsa_l", replace=[["second line\r\n", "second line\r\nappended\r\n"]])
dkim_case("esp_unaligned", "rsa_esp", keys=[("s1._domainkey.esp.example", RSA_KEY)])
dkim_case("esp_unaligned_spf_pass", "rsa_esp", keys=[("s1._domainkey.esp.example", RSA_KEY)], ip=ALLOWED,
          extra=[["txt", "example.com", SPF]])
dkim_case("sub_d_relaxed", "rsa_sub_d", keys=[("s1._domainkey.mail.example.com", RSA_KEY)])
dkim_case("sub_d_strict", "rsa_sub_d", keys=[("s1._domainkey.mail.example.com", RSA_KEY)],
          extra=[["txt", "_dmarc.example.com", "v=DMARC1; p=reject; adkim=s"]])
dkim_case("sub_from", "rsa_sub_from")
dkim_case("sub_d_both", "rsa_sub_d_both", keys=[("s1._domainkey.mail.example.com", RSA_KEY)])
dkim_case("atps_none", "rsa_atps", keys=[("s1._domainkey.esp.example", RSA_KEY)],
          extra=[["txt", "esp.example._atps.example.com", "v=ATPS1;"]])
dkim_case("atps_missing", "rsa_atps", keys=[("s1._domainkey.esp.example", RSA_KEY)])
dkim_case("atps_sha256", "rsa_atps_sha256", keys=[("s1._domainkey.esp.example", RSA_KEY)])
dkim_case("atps_other_from", "rsa_atps_other", keys=[("s1._domainkey.esp.example", RSA_KEY)])
dkim_case("multi_ed_esp", "multi_ed_esp",
          keys=[("s1._domainkey.example.com", ED_KEY), ("s2._domainkey.esp.example", RSA_B_KEY)])
dkim_case("multi_ed_esp_ed_broken", "multi_ed_esp",
          keys=[("s1._domainkey.example.com", RSA_KEY), ("s2._domainkey.esp.example", RSA_B_KEY)])
dkim_case("multi_ed_esp_esp_missing", "multi_ed_esp", keys=[("s1._domainkey.example.com", ED_KEY)])
dkim_case("multi_ed_esp_both_missing", "multi_ed_esp", keys=[])
dkim_case("multi_ed_esp_temp", "multi_ed_esp", keys=[("s2._domainkey.esp.example", RSA_B_KEY)],
          extra=[["temp", "s1._domainkey.example.com"]])
dkim_case("multi_ed_esp_temp_and_fail", "multi_ed_esp", keys=[("s2._domainkey.esp.example", RSA_KEY)],
          extra=[["temp", "s1._domainkey.example.com"]])
dkim_case("multi_rsa_rsa", "multi_rsa_rsa",
          keys=[("s1._domainkey.example.com", RSA_KEY), ("s2._domainkey.example.com", RSA_B_KEY)])
dkim_case("multi_rsa_rsa_body", "multi_rsa_rsa",
          keys=[("s1._domainkey.example.com", RSA_KEY), ("s2._domainkey.example.com", RSA_B_KEY)],
          replace=[["BODYTOKEN", "CHANGED"]])
dkim_case("multi_rsa_rsa_one_key", "multi_rsa_rsa", keys=[("s2._domainkey.example.com", RSA_B_KEY)])
dkim_case("multi_esp_then_ex", "multi_esp_then_ex",
          keys=[("s1._domainkey.esp.example", RSA_KEY), ("ed._domainkey.example.com", ED_KEY)])
dkim_case("multi_esp_then_ex_revoked", "multi_esp_then_ex",
          keys=[("s1._domainkey.esp.example", RSA_KEY), ("ed._domainkey.example.com", "v=DKIM1; p=")])
dkim_case("unsigned_header_added", "rsa_basic", prepend="X-Extra: 1\r\n")
dkim_case("from_added_not_oversigned", "rsa_basic", prepend="From: Eve <eve@example.com>\r\n")
dkim_case("from_added_oversigned", "rsa_oversign", prepend="From: Eve <eve@example.com>\r\n")
dkim_case("cc_added_oversigned", "rsa_oversign", prepend="Cc: eve@example.com\r\n")
dkim_case("garbage_signature_first", "rsa_basic", prepend="DKIM-Signature: garbage\r\n")
dkim_case("only_garbage_signature", "rsa_basic", replace=[["DKIM-Signature:", "X-Old-Signature:"]],
          prepend="DKIM-Signature: v=1; a=rsa-sha256; d=example.com; s=s1; h=from; bh=AAAA; b=AAAA\r\n")
TAG_MUTATIONS = [
    ("v2", "v=1;", "v=2;"),
    ("no_v", "v=1; ", ""),
    ("a_sha512", "a=rsa-sha256", "a=rsa-sha512"),
    ("a_sha1", "a=rsa-sha256", "a=rsa-sha1"),
    ("a_ed", "a=rsa-sha256", "a=ed25519-sha256"),
    ("a_upper", "a=rsa-sha256", "a=RSA-SHA256"),
    ("c_bad", "c=relaxed/relaxed", "c=relaxed/foo"),
    ("c_header_only", "c=relaxed/relaxed", "c=relaxed"),
    ("c_simple_only", "c=relaxed/relaxed", "c=simple"),
    ("d_other", "d=example.com", "d=other.example"),
    ("d_upper", "d=example.com", "d=EXAMPLE.com"),
    ("no_d", "d=example.com; ", ""),
    ("no_s", "s=s1; ", ""),
    ("s_other", "s=s1", "s=s9"),
    ("bh_bad", "; bh=", "; bh=AAAA"),
    ("b_bad", "; b=", "; b=AAAA"),
    ("b_invalid_char", "; b=", "; b=*"),
    ("no_h", "h=", "x-h="),
    ("h_no_from", "h=From:", "h="),
    ("t_future", "; t=", "; t=9"),
    ("x_before_t", "; t=", "; x=1; t="),
    ("l_zero", "; t=", "; l=0; t="),
    ("z_tag", "; t=", "; z=From:ann@example.com; t="),
    ("i_mismatch", "; t=", "; i=ann@other.example; t="),
    ("i_sub", "; t=", "; i=@mail.example.com; t="),
    ("q_dns", "; t=", "; q=dns/txt; t="),
    ("q_other", "; t=", "; q=http; t="),
    ("dup_tag", "; t=", "; s=s2; t="),
    ("unknown_tag", "; t=", "; foo=bar; t="),
    ("atps_dup", "; t=", "; atps=example.com; atps=example.net; t="),
    ("r_y", "; t=", "; r=y; t="),
    ("header_name_lower", "DKIM-Signature:", "dkim-signature:"),
    ("header_name_space", "DKIM-Signature:", "DKIM-Signature :"),
]
for name, old, new in TAG_MUTATIONS:
    dkim_case("tag_" + name, "rsa_basic", replace=[[old, new]])
dkim_case("tag_d_other_with_key", "rsa_basic", keys=[("s1._domainkey.other.example", RSA_KEY)],
          replace=[["d=example.com", "d=other.example"]])
dkim_case("no_from_header", "rsa_basic", replace=[["From: Ann <ann@example.com>\r\n", ""]])
dkim_case("no_headers", "rsa_basic", raw="\r\nbody only\r\n")
dkim_case("empty_message", "rsa_basic", raw="")
dkim_case("headers_only_no_body", "rsa_basic", raw="From: ann@example.com\r\nSubject: x\r\n")
dkim_case("header_without_newline", "rsa_basic", raw="From: ann@example.com")
dkim_case("colonless_line", "rsa_basic", raw="From: ann@example.com\r\nnot a header\r\nSubject: x\r\n\r\nbody\r\n")
write("dkim", "check", dkim)

# ---------------------------------------------------------------- DMARC

dmarc = []


def dmarc_case(name, record, ip=ALLOWED, mail_from="ann@example.com", frm="Ann <ann@example.com>", extra=(),
               spf_dns=(("example.com", SPF),), raw=None, **rest):
    dns = [["txt", k, v] for k, v in spf_dns] + list(extra)
    if record is not None:
        dns.append(["txt", "_dmarc.example.com", record])
    dmarc.append(check("dmarc_" + name, dns, ip=ip, mail_from=mail_from, raw=raw or msg(frm=frm), **rest))


for p in ["none", "quarantine", "reject", "bogus", "REJECT", ""]:
    dmarc_case(f"p_{p or 'empty'}_fail", f"v=DMARC1; p={p}", ip=OTHER)
    dmarc_case(f"p_{p or 'empty'}_pass", f"v=DMARC1; p={p}")
dmarc_case("no_p_with_rua", "v=DMARC1; rua=mailto:d@example.com", ip=OTHER)
dmarc_case("no_p_without_rua", "v=DMARC1; adkim=s", ip=OTHER)
dmarc_case("no_p_bad_rua", "v=DMARC1; rua=https://example.com", ip=OTHER)
dmarc_case("no_p_rua_two", "v=DMARC1; rua=mailto:a@example.com,mailto:b@example.com!10m", ip=OTHER)
dmarc_case("v_dmarc2", "v=DMARC2; p=reject", ip=OTHER)
dmarc_case("no_v", "p=reject", ip=OTHER)
dmarc_case("v_not_first", "p=reject; v=DMARC1", ip=OTHER)
dmarc_case("uppercase", "V=DMARC1; P=REJECT", ip=OTHER)
dmarc_case("no_spaces", "v=DMARC1;p=reject;", ip=OTHER)
dmarc_case("garbage", "hello", ip=OTHER)
dmarc_case("pct_0", "v=DMARC1; p=reject; pct=0", ip=OTHER)
dmarc_case("pct_bad", "v=DMARC1; p=reject; pct=abc", ip=OTHER)
dmarc_case("t_y_reject", "v=DMARC1; p=reject; t=y", ip=OTHER)
dmarc_case("t_y_quarantine", "v=DMARC1; p=quarantine; t=y", ip=OTHER)
dmarc_case("t_y_none", "v=DMARC1; p=none; t=y", ip=OTHER)
dmarc_case("t_n", "v=DMARC1; p=reject; t=n", ip=OTHER)
dmarc_case("unknown_tags", "v=DMARC1; p=reject; foo=bar; ri=86400; fo=1; rf=afrf", ip=OTHER)
dmarc_case("aspf_s_sub_mail_from", "v=DMARC1; p=reject; aspf=s", mail_from="b@mail.example.com",
           spf_dns=[("mail.example.com", SPF)])
dmarc_case("aspf_r_sub_mail_from", "v=DMARC1; p=reject; aspf=r", mail_from="b@mail.example.com",
           spf_dns=[("mail.example.com", SPF)])
dmarc_case("aspf_bad", "v=DMARC1; p=reject; aspf=x", mail_from="b@mail.example.com",
           spf_dns=[("mail.example.com", SPF)])
dmarc_case("sub_from_sp", "v=DMARC1; p=none; sp=reject", ip=OTHER, frm="Ann <ann@mail.example.com>",
           mail_from="ann@mail.example.com", spf_dns=[("mail.example.com", SPF)])
dmarc_case("sub_from_no_sp", "v=DMARC1; p=quarantine", ip=OTHER, frm="Ann <ann@mail.example.com>",
           mail_from="ann@mail.example.com", spf_dns=[("mail.example.com", SPF)])
dmarc_case("sub_from_own_record", "v=DMARC1; p=none; sp=reject", ip=OTHER, frm="Ann <ann@mail.example.com>",
           mail_from="ann@mail.example.com", spf_dns=[("mail.example.com", SPF)],
           extra=[["txt", "_dmarc.mail.example.com", "v=DMARC1; p=quarantine"]])
dmarc_case("sub_from_np", "v=DMARC1; p=none; sp=quarantine; np=reject", ip=OTHER, frm="Ann <ann@nx.example.com>",
           mail_from="ann@nx.example.com", spf_dns=[])
dmarc_case("sub_from_np_existing", "v=DMARC1; p=none; sp=quarantine; np=reject", ip=OTHER,
           frm="Ann <ann@host.example.com>", mail_from="ann@host.example.com", spf_dns=[],
           extra=[["a", "host.example.com", "192.0.2.1"]])
dmarc_case("deep_sub_from", "v=DMARC1; p=reject", ip=OTHER, frm="Ann <ann@a.b.c.d.e.f.g.h.example.com>",
           mail_from="ann@a.b.c.d.e.f.g.h.example.com", spf_dns=[])
dmarc_case("relaxed_org_spf", "v=DMARC1; p=reject", frm="Ann <ann@mail.example.com>",
           mail_from="bounce@example.com")
dmarc_case("relaxed_org_spf_sibling", "v=DMARC1; p=reject", frm="Ann <ann@mail.example.com>",
           mail_from="bounce@out.example.com", spf_dns=[("out.example.com", SPF)])
dmarc_case("psd_y", "v=DMARC1; p=none", frm="Ann <ann@shop.brand.example>", mail_from="b@other.brand.example",
           spf_dns=[("other.brand.example", SPF)], extra=[["txt", "_dmarc.brand.example", "v=DMARC1; p=reject; psd=y"]])
dmarc_case("psd_n_org", None, frm="Ann <ann@a.org.example>", mail_from="b@b.org.example",
           spf_dns=[("b.org.example", SPF)], extra=[["txt", "_dmarc.org.example", "v=DMARC1; p=reject; psd=n"]])
dmarc_case("psd_y_tld", None, frm="Ann <ann@a.org.example>", mail_from="b@b.org.example",
           spf_dns=[("b.org.example", SPF)], extra=[["txt", "_dmarc.example", "v=DMARC1; p=reject; psd=y"]])
dmarc_case("psd_u", None, frm="Ann <ann@a.org.example>", mail_from="b@b.org.example",
           spf_dns=[("b.org.example", SPF)], extra=[["txt", "_dmarc.org.example", "v=DMARC1; p=reject; psd=u"]])
dmarc_case("single_label_from", "v=DMARC1; p=reject", ip=OTHER, frm="ann@localhost", spf_dns=[],
           extra=[["txt", "_dmarc.localhost", "v=DMARC1; p=reject"]])
dmarc_case("temp_record", None, ip=OTHER, extra=[["temp", "_dmarc.example.com"]])
dmarc_case("temp_record_spf_pass", None, extra=[["temp", "_dmarc.example.com"]])
dmarc_case("temp_org_record", None, ip=OTHER, frm="Ann <ann@mail.example.com>", mail_from="ann@mail.example.com",
           spf_dns=[], extra=[["temp", "_dmarc.example.com"]])
dmarc_case("spf_temp", REJECT, spf_dns=[], extra=[["temp", "example.com"]])
dmarc_case("spf_softfail", REJECT, ip=OTHER, spf_dns=[("example.com", "v=spf1 ~all")])
dmarc_case("spf_neutral", REJECT, ip=OTHER, spf_dns=[("example.com", "v=spf1 ?all")])
dmarc_case("spf_permerror", REJECT, spf_dns=[("example.com", "v=spf1 bogus")])
dmarc_case("null_sender_helo_aligned", REJECT, mail_from=None, helo="example.com", spf_dns=[("example.com", SPF)])
dmarc_case("null_sender_helo_other", REJECT, mail_from=None, spf_dns=[("mail.example.com", SPF)])
dmarc_case("two_from_domains", REJECT, ip=OTHER, frm="ann@example.com, bob@other.example")
dmarc_case("two_from_same_domain", REJECT, ip=OTHER, frm="ann@example.com, bob@EXAMPLE.com")
dmarc_case("two_from_headers", REJECT, ip=OTHER, raw=msg(extra="From: bob@other.example\r\n"))
dmarc_case("no_from", REJECT, ip=OTHER, raw="To: x@orbit.test\r\nSubject: hi\r\n\r\nbody\r\n")
dmarc_case("from_no_domain", REJECT, ip=OTHER, frm="Ann <ann>")
dmarc_case("from_empty", REJECT, ip=OTHER, frm="")
dmarc_case("from_group", REJECT, ip=OTHER, frm="Team: ann@example.com, bob@example.com;")
dmarc_case("from_group_empty", REJECT, ip=OTHER, frm="undisclosed-recipients:;")
dmarc_case("from_comment", REJECT, ip=OTHER, frm="ann@example.com (Ann)")
dmarc_case("from_name_comment", REJECT, ip=OTHER, frm="ann (Ann Example)")
dmarc_case("from_quoted_name", REJECT, ip=OTHER, frm='"Example, Ann" <ann@example.com>')
dmarc_case("from_quoted_at", REJECT, ip=OTHER, frm='"bob@other.example" <ann@example.com>')
dmarc_case("from_encoded_name", REJECT, ip=OTHER, frm="=?utf-8?q?Ann_=C3=A9?= <ann@example.com>")
dmarc_case("from_encoded_b", REJECT, ip=OTHER, frm="=?UTF-8?B?QW5u?= <ann@example.com>")
dmarc_case("from_encoded_latin1", REJECT, ip=OTHER, frm="=?iso-8859-1?q?Ann_=E9?= <ann@example.com>")
dmarc_case("from_uppercase", REJECT, ip=OTHER, frm="Ann <ANN@EXAMPLE.COM>")
dmarc_case("from_upper_spf_aligned", REJECT, frm="Ann <ANN@EXAMPLE.COM>")
dmarc_case("from_trailing_dot", REJECT, ip=OTHER, frm="Ann <ann@example.com.>")
dmarc_case("from_angle_route", REJECT, ip=OTHER, frm="Ann <@relay.example:ann@example.com>")
dmarc_case("from_unclosed_angle", REJECT, ip=OTHER, frm="Ann <ann@example.com")
dmarc_case("from_bare_lf_folded", REJECT, ip=OTHER, raw="From: Ann\n <ann@example.com>\nSubject: x\n\nbody\n")
dmarc_case("from_folded", REJECT, ip=OTHER, raw="From: Ann\r\n\t<ann@example.com>\r\nSubject: x\r\n\r\nbody\r\n")
dmarc_case("from_lowercase_name", REJECT, ip=OTHER, raw="from: ann@example.com\r\nSubject: x\r\n\r\nbody\r\n")
dmarc_case("from_idn", "v=DMARC1; p=reject", ip=OTHER, frm="ann@bücher.example", spf_dns=[],
           extra=[["txt", "_dmarc.xn--bcher-kva.example", "v=DMARC1; p=quarantine"]])
dmarc_case("from_idn_ulabel_record", None, ip=OTHER, frm="ann@bücher.example", spf_dns=[],
           extra=[["txt", "_dmarc.bücher.example", "v=DMARC1; p=quarantine"]])
dmarc_case("from_escaped", REJECT, ip=OTHER, frm='"Ann \\"A\\"" <ann@example.com>')
dmarc_case("from_spaces_in_addr", REJECT, ip=OTHER, frm="ann @ example.com")
write("dmarc", "check", dmarc)

# ---------------------------------------------------------------- relayed

relayed = []


def relayed_case(name, spf_value, mail_from="ann@example.com", helo="mail.example.com", record=REJECT, extra=(),
                 **rest):
    dns = [["txt", "_dmarc.example.com", record]] + list(extra)
    relayed.append(check("relayed_" + name, dns, relayed=True, provider_spf=spf_value, mail_from=mail_from,
                         helo=helo, **rest))


for v in ["pass", "fail", "softfail", "neutral", "none", "temperror", "permerror"]:
    relayed_case(f"{v}_domain", {"verdict": v, "domain": "example.com"})
    relayed_case(f"{v}_empty_domain", {"verdict": v, "domain": ""})
relayed_case("none", None)
relayed_case("upper_domain", {"verdict": "pass", "domain": "EXAMPLE.COM"})
relayed_case("other_domain", {"verdict": "pass", "domain": "bounce.other.example"})
relayed_case("sub_domain", {"verdict": "pass", "domain": "bounce.example.com"})
relayed_case("empty_domain_no_mail_from", {"verdict": "pass", "domain": ""}, mail_from=None, helo="example.com.")
relayed_case("empty_domain_mail_from_no_at", {"verdict": "pass", "domain": ""}, mail_from="nobody", helo="example.com")
relayed_case("none_no_mail_from", None, mail_from=None)
relayed_case("empty_mail_from", {"verdict": "pass", "domain": ""}, mail_from="", helo="example.com")
relayed_case("dkim_pass", None, eml="signed/rsa_basic.eml", extra=[["txt", "s1._domainkey.example.com", RSA_KEY]])
relayed_case("dkim_temp", None, eml="signed/rsa_basic.eml", extra=[["temp", "s1._domainkey.example.com"]])
relayed_case("no_headers", {"verdict": "pass", "domain": "example.com"}, raw="")
write("relayed", "check", relayed)

# ---------------------------------------------------------------- headers: strip, trusted, provider SPF

headers = []


def header_case(name, op, raw, id="orbit.test"):
    headers.append({"name": f"{op}_{name}", "op": op, "raw": raw, "id": id})


# Rust tests
STRIP_RAW = ("Authentication-Results: orbit.example; spf=pass smtp.mailfrom=evil.example\r\n"
             "Authentication-Results: mx.other.example; spf=fail\r\n"
             "Authentication-Results: (comment) \"ORBIT.example\"; dkim=pass\r\n"
             "From: Ann <ann@example.com>\r\n"
             "Authentication-Results: orbit.example.evil; dmarc=pass\r\n"
             "\r\nAuthentication-Results: orbit.example; body text\r\n")
header_case("rust_forged_and_quoted", "strip", STRIP_RAW, "orbit.example")
header_case("rust_bare_lf", "strip", "Authentication-Results: orbit.example; spf=pass\nSubject: hi\n\nbody\n",
            "orbit.example")
variants = {
    "folded": "Authentication-Results: orbit.test;\r\n\tspf=pass smtp.mailfrom=a.example;\r\n dkim=none\r\nSubject: x\r\n\r\nb\r\n",
    "case_name": "AUTHENTICATION-RESULTS: Orbit.Test; spf=pass\r\nauthentication-results: orbit.test; x\r\n\r\nb\r\n",
    "name_space": "Authentication-Results : orbit.test; spf=pass\r\nSubject: x\r\n\r\nb\r\n",
    "name_tab": "Authentication-Results\t: orbit.test; spf=pass\r\n\r\nb\r\n",
    "no_space_value": "Authentication-Results:orbit.test;spf=pass\r\n\r\nb\r\n",
    "id_then_comment": "Authentication-Results: orbit.test(comment); spf=pass\r\n\r\nb\r\n",
    "nested_comment": "Authentication-Results: (a (b) \\) c) orbit.test; spf=pass\r\n\r\nb\r\n",
    "quoted_escape": "Authentication-Results: \"orbit\\.test\"; spf=pass\r\n\r\nb\r\n",
    "quoted_unclosed": "Authentication-Results: \"orbit.test\r\n\r\nb\r\n",
    "id_only": "Authentication-Results: orbit.test\r\n\r\nb\r\n",
    "id_version": "Authentication-Results: orbit.test 1; spf=pass\r\n\r\nb\r\n",
    "empty_value": "Authentication-Results:\r\nSubject: x\r\n\r\nb\r\n",
    "prefix_id": "Authentication-Results: orbit.testing; spf=pass\r\n\r\nb\r\n",
    "last_header_no_body": "Subject: x\r\nAuthentication-Results: orbit.test; spf=pass\r\n",
    "no_final_newline": "Subject: x\r\nAuthentication-Results: orbit.test; spf=pass",
    "continuation_first": " folded first\r\nAuthentication-Results: orbit.test; spf=pass\r\n\r\nb\r\n",
    "colonless": "garbage line\r\nAuthentication-Results: orbit.test; spf=pass\r\n\r\nb\r\n",
    "multiple": ("Authentication-Results: orbit.test; a\r\nX: 1\r\nAuthentication-Results: orbit.test; b\r\n"
                 "Authentication-Results: other; c\r\n\r\nb\r\n"),
    "cr_only": "Authentication-Results: orbit.test; spf=pass\rSubject: x\r\n\r\nb\r\n",
    "empty": "",
    "body_only": "\r\nAuthentication-Results: orbit.test; spf=pass\r\n",
    "utf8": "Subject: héllo\r\nAuthentication-Results: orbit.test; spf=pass (é)\r\n\r\nbödy\r\n",
    "arc_lookalike": "ARC-Authentication-Results: i=1; orbit.test; spf=pass\r\n\r\nb\r\n",
    "lf_folded": "Authentication-Results: orbit.test;\n spf=pass\nSubject: x\n\nb\n",
}
for name, raw in variants.items():
    header_case(name, "strip", raw)

TRUSTED = [
    ("rust_own_results",
     "Authentication-Results: relay.example; spf=pass smtp.mailfrom=example.com; dkim=fail header.d=example.com; "
     "dmarc=fail policy.dmarc=quarantine header.from=example.com\r\nSubject: hi\r\n\r\nbody\r\n", "relay.example"),
    ("rust_gmail_topmost",
     "Authentication-Results: mx.google.com;\r\n       dkim=pass header.i=@example.com header.s=s1 header.b=abc;\r\n"
     "       spf=pass (google.com: domain of ann@example.com designates 192.0.2.10 as permitted sender) "
     "smtp.mailfrom=ann@example.com;\r\n       dmarc=pass (p=REJECT sp=REJECT dis=NONE) header.from=example.com\r\n"
     "Authentication-Results: mx.google.com; spf=fail smtp.mailfrom=evil.example\r\n\r\nbody\r\n", "mx.google.com"),
    ("rust_temp", "Authentication-Results: relay.example; spf=temperror; dkim=none; dmarc=temperror\r\n\r\nbody\r\n",
     "relay.example"),
    ("rust_none", "Authentication-Results: relay.example; none\r\n\r\nbody\r\n", "relay.example"),
    ("rust_missing", "Authentication-Results: other.example; spf=pass\r\n\r\nbody\r\n", "relay.example"),
    ("gmail_fail_comment", "Authentication-Results: mx.google.com; dmarc=fail (p=QUARANTINE sp=NONE dis=QUARANTINE) "
                           "header.from=example.com\r\n\r\nb\r\n", "mx.google.com"),
    ("gmail_fail_comment_lower", "Authentication-Results: mx.google.com; dmarc=fail (P=reject) header.from=x.example\r\n"
                                 "\r\nb\r\n", "mx.google.com"),
    ("policy_bad_then_comment", "Authentication-Results: r; dmarc=fail policy.dmarc=bogus (p=reject)\r\n\r\nb\r\n", "r"),
    ("comment_bad_policy", "Authentication-Results: r; dmarc=fail (p=bogus p=reject)\r\n\r\nb\r\n", "r"),
    ("dmarc_fail_no_policy", "Authentication-Results: r; dmarc=fail\r\n\r\nb\r\n", "r"),
    ("dmarc_bestguesspass", "Authentication-Results: r; dmarc=bestguesspass header.from=a.example\r\n\r\nb\r\n", "r"),
    ("dmarc_two_entries", "Authentication-Results: r; dmarc=pass header.from=a.example; dmarc=fail\r\n\r\nb\r\n", "r"),
    ("dkim_multi_rank", "Authentication-Results: r; dkim=fail header.d=a.example; dkim=neutral header.d=b.example; "
                        "dkim=pass header.d=c.example; dkim=temperror header.d=d.example\r\n\r\nb\r\n", "r"),
    ("dkim_multi_tie", "Authentication-Results: r; dkim=fail header.d=a.example; dkim=policy header.d=b.example\r\n\r\nb\r\n",
     "r"),
    ("dkim_header_i", "Authentication-Results: r; dkim=pass header.i=ann@Sub.Example.COM.\r\n\r\nb\r\n", "r"),
    ("dkim_softfail", "Authentication-Results: r; dkim=softfail header.d=a.example\r\n\r\nb\r\n", "r"),
    ("spf_helo", "Authentication-Results: r; spf=pass smtp.helo=mail.example.com\r\n\r\nb\r\n", "r"),
    ("spf_prefers_mailfrom", "Authentication-Results: r; spf=none smtp.helo=h.example; spf=fail "
                             "smtp.mailfrom=a@m.example\r\n\r\nb\r\n", "r"),
    ("spf_hardfail", "Authentication-Results: r; spf=hardfail smtp.mailfrom=a.example\r\n\r\nb\r\n", "r"),
    ("spf_unknown", "Authentication-Results: r; spf=weird smtp.mailfrom=a.example\r\n\r\nb\r\n", "r"),
    ("spf_upper", "Authentication-Results: r; SPF=PASS SMTP.MAILFROM=A@B.EXAMPLE\r\n\r\nb\r\n", "r"),
    ("spf_unsafe_domain", "Authentication-Results: r; spf=pass smtp.mailfrom=a@b<script>.example\r\n\r\nb\r\n", "r"),
    ("spf_quoted_semicolon", "Authentication-Results: r; spf=pass smtp.mailfrom=\"a;b\"@c.example\r\n\r\nb\r\n", "r"),
    ("method_version", "Authentication-Results: r; dkim/1=pass header.d=a.example\r\n\r\nb\r\n", "r"),
    ("escaped_comment", "Authentication-Results: r; dmarc=fail (x \\) p=reject) header.from=a.example\r\n\r\nb\r\n", "r"),
    ("quoted_id", "Authentication-Results: \"R\"; spf=pass\r\n\r\nb\r\n", "r"),
    ("no_results", "Authentication-Results: r;\r\n\r\nb\r\n", "r"),
    ("comment_id", "Authentication-Results: (c) r (d); spf=pass\r\n\r\nb\r\n", "r"),
    ("folded_lf", "Authentication-Results: r;\n spf=pass\n smtp.mailfrom=a.example\n\nb\n", "r"),
    ("utf8_comment", "Authentication-Results: r; spf=pass (é) smtp.mailfrom=a.example\r\n\r\nb\r\n", "r"),
    ("arc_ignored", "ARC-Authentication-Results: i=1; r; spf=pass\r\n\r\nb\r\n", "r"),
    ("unterminated_comment", "Authentication-Results: r; spf=pass (open smtp.mailfrom=a.example\r\n\r\nb\r\n", "r"),
    ("long_domain", "Authentication-Results: r; dmarc=pass header.from=" + "a" * 250 + ".example\r\n\r\nb\r\n", "r"),
]
for name, raw, id in TRUSTED:
    header_case(name, "trusted", raw, id)

PROVIDER_RECEIVED = "Received: from mx.provider.example by relay.provider.example; Thu, 22 Oct 2026 10:00:00 +0000\r\n"
RECEIVED_SPF = [
    ("rust_topmost", "Received-SPF: pass (provider: domain designates sender) client-ip=192.0.2.10; "
                     "envelope-from=\"ann@example.com\"; helo=mail.example.com;\r\n"
                     "Received-SPF: fail (forged)\r\n" + PROVIDER_RECEIVED + "Subject: x\r\n\r\nb\r\n"),
    ("rust_below_received", PROVIDER_RECEIVED + "Received-SPF: pass envelope-from=ann@example.com\r\n\r\nb\r\n"),
    ("rust_no_received", "Received-SPF: pass envelope-from=ann@example.com\r\n\r\nb\r\n"),
    ("helo_only", "Received-SPF: softfail helo=Mail.Example.COM.\r\n" + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("no_pairs", "Received-SPF: Neutral\r\n" + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("empty", "Received-SPF:\r\n" + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("envelope_no_at", "Received-SPF: pass envelope-from=example.com; helo=h.example\r\n" + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("envelope_empty", "Received-SPF: none envelope-from=<>; helo=h.example\r\n" + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("uppercase_keys", "Received-SPF: PASS (x) ENVELOPE-FROM=a@B.example; HELO=c\r\n" + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("key_after_comment", "Received-SPF: pass (comment; with semicolon) receiver=x; envelope-from=a@d.example\r\n"
     + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("folded", "Received-SPF: pass (x)\r\n\tclient-ip=192.0.2.1;\r\n\tenvelope-from=a@f.example;\r\n"
     + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("unknown_result", "Received-SPF: maybe envelope-from=a@g.example\r\n" + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("hardfail", "Received-SPF: hardfail envelope-from=a@g.example\r\n" + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("name_case", "received-spf: pass envelope-from=a@h.example\r\nRECEIVED: x\r\n\r\nb\r\n"),
    ("two_above", "Received-SPF: temperror envelope-from=a@i.example\r\nReceived-SPF: pass envelope-from=a@j.example\r\n"
     + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("received_first", PROVIDER_RECEIVED + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("quoted_with_spaces", "Received-SPF: pass envelope-from = \" a@k.example \" ;\r\n" + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("equals_in_value", "Received-SPF: pass identity=mailfrom; envelope-from=a=b@l.example\r\n"
     + PROVIDER_RECEIVED + "\r\nb\r\n"),
]
for name, raw in RECEIVED_SPF:
    header_case(name, "provider_received", raw)
AR = [
    ("rust_provider_ar", "Authentication-Results: mx.provider.example; spf=pass smtp.mailfrom=ann@example.com\r\n"
                         "Authentication-Results: mx.provider.example; spf=fail\r\n" + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("rust_other_id", "Authentication-Results: other.example; spf=pass smtp.mailfrom=ann@example.com\r\n"
     + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("below_received", PROVIDER_RECEIVED + "Authentication-Results: mx.provider.example; spf=pass\r\n\r\nb\r\n"),
    ("helo_domain", "Authentication-Results: MX.Provider.Example; spf=softfail smtp.helo=h.example\r\n"
     + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("no_spf", "Authentication-Results: mx.provider.example; dkim=pass\r\n" + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("quoted_id", "Authentication-Results: \"mx.provider.example\"; spf=pass smtp.mailfrom=a@q.example\r\n"
     + PROVIDER_RECEIVED + "\r\nb\r\n"),
    ("no_received", "Authentication-Results: mx.provider.example; spf=pass\r\n\r\nb\r\n"),
]
for name, raw in AR:
    header_case(name, "provider_ar", raw, "mx.provider.example")
write("headers", "header", headers)

# ---------------------------------------------------------------- Authentication-Results values


def outcome(spf="pass", dkim="pass", dmarc={"result": "pass"}, spf_domain="example.com", dkim_domain="example.com",
            from_domain="example.com", aligned=None, temp=False):
    return {"spf": spf, "dkim": dkim, "dmarc": dmarc, "aligned_domain": aligned, "temp_error": temp,
            "spf_domain": spf_domain, "dkim_domain": dkim_domain, "from_domain": from_domain}


results = [
    {"name": "rust_value", "id": "orbit.example",
     "outcome": outcome(dkim="fail", dmarc={"result": "fail", "policy": "reject"})},
    {"name": "rust_without_domains", "id": "orbit.example",
     "outcome": outcome(spf="none", dkim="none", dmarc={"result": "none"}, spf_domain=None, dkim_domain=None, from_domain=None)},
    {"name": "rust_unsafe", "id": "orbit.example",
     "outcome": outcome(spf_domain="bad domain", dkim_domain="x;y", from_domain="ok.example")},
    {"name": "softfail_dkim", "outcome": outcome(dkim="softfail")},
    {"name": "temperror_all", "outcome": outcome(spf="temperror", dkim="temperror", dmarc={"result": "temperror"})},
    {"name": "permerror", "outcome": outcome(spf="permerror", dkim="permerror", dmarc={"result": "fail", "policy": "none"})},
    {"name": "quarantine", "outcome": outcome(spf="neutral", dkim="neutral", dmarc={"result": "fail", "policy": "quarantine"})},
    {"name": "empty_domain", "outcome": outcome(spf_domain="", dkim_domain="", from_domain="")},
    {"name": "long_domain_ok", "outcome": outcome(spf_domain="a" * 245 + ".example")},
    {"name": "long_domain_too_long", "outcome": outcome(spf_domain="a" * 246 + ".example")},
    {"name": "underscore_domain", "outcome": outcome(dkim_domain="_s.example")},
    {"name": "unicode_domain", "outcome": outcome(from_domain="bücher.example")},
    {"name": "uppercase_domain", "outcome": outcome(from_domain="EXAMPLE.com")},
    {"name": "empty_id", "id": "", "outcome": outcome()},
]
write("results", "results", results)

# ---------------------------------------------------------------- signing (Orbit's sign_message)

sign_cases = []


def sign_case(name, raw, key="rsa", domain="example.com", selector="o2026a", **rest):
    sign_cases.append({"name": name, "raw": raw, "key": key, "domain": domain, "selector": selector, **rest})


sign_case("basic", msg())
sign_case("multi_body", msg(BODY))
sign_case("empty_body", msg(""))
sign_case("all_headers", "From: Ann <ann@example.com>\r\nTo: a@x.example\r\nCc: b@x.example\r\nSubject: Hi\r\n"
                         "Reply-To: r@example.com\r\nIn-Reply-To: <0@x.example>\r\nReferences: <a@x> <b@x>\r\n"
                         "MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n"
                         "Message-ID: <1@example.com>\r\nDate: Thu, 22 Oct 2026 10:00:00 +0000\r\n\r\nbody\r\n")
sign_case("only_from", "From: ann@example.com\r\n\r\nbody\r\n")
sign_case("no_signed_headers", "X-Only: 1\r\n\r\nbody\r\n")
sign_case("empty_message", "")
sign_case("body_only", "\r\nbody\r\n")
sign_case("lowercase_names", "from: ann@example.com\r\nto: b@x.example\r\nsubject: hi\r\nmime-version: 1.0\r\n\r\nb\r\n")
sign_case("uppercase_names", "FROM: ann@example.com\r\nTO: b@x.example\r\nSUBJECT: hi\r\n\r\nb\r\n")
sign_case("repeated_headers", "From: ann@example.com\r\n" + "To: a@x.example\r\n" * 6 + "References: <a@x>\r\n" * 4
          + "Content-Type: text/plain\r\n" * 3 + "\r\nb\r\n")
sign_case("folded_values", "From: Ann\r\n <ann@example.com>\r\nSubject:   lots   of\r\n\t  space  \r\n"
                           "To: a@x.example,\r\n b@x.example\r\n\r\nline  with  spaces  \r\n\r\n\r\n")
sign_case("bare_lf", msg(BODY).replace("\r\n", "\n"))
sign_case("no_final_newline", "From: ann@example.com\r\nSubject: hi\r\n\r\nbody without newline")
sign_case("headers_only", "From: ann@example.com\r\nSubject: hi\r\n")
sign_case("header_no_newline", "From: ann@example.com")
sign_case("long_subject", msg(subject="x" * 300))
sign_case("utf8", msg("héllo wörld", subject="=?utf-8?q?h=C3=A9llo?="))
sign_case("long_domain", msg(), domain="a-very-long-subdomain-name-for-testing.mail.example-company-domain.com",
          selector="o2026zz")
sign_case("whitespace_name", "From : ann@example.com\r\nSubject: hi\r\n\r\nb\r\n")
sign_case("colonless_line", "From: ann@example.com\r\nnot a header\r\nSubject: hi\r\n\r\nb\r\n")
sign_case("key_3072", msg(), key="rsa3072")
sign_case("key_4096", msg(), key="rsa4096")
sign_case("key_rsa_b", msg(), key="rsa_b")
for bad in ["rsa1024", "rsa512", "rsa2047", "rsa_e3", "ec256", "ed_ossl", "ed25519"]:
    sign_case(f"key_{bad}", msg(), key=bad)
sign_case("key_garbage", msg(), key_b64=base64.b64encode(b"not a key").decode())
sign_case("key_empty", msg(), key_b64="")
write("sign", "sign", sign_cases)

# ---------------------------------------------------------------- selectors

write("selector", "selector", [{"name": f"{y}_{n}", "year": y, "n": n} for y, n in
                               [(2026, 0), (2026, 1), (2026, 25), (2026, 26), (2026, 27), (2026, 51), (2026, 52),
                                (2026, 701), (2026, 702), (2026, 18277), (2026, 18278), (1999, 4294967295),
                                (-5, 3), (0, 0)]])
print("cases written")
