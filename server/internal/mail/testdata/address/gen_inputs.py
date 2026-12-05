# Writes inputs.json: addresses and domains for the address golden (normalize_address, normalize_domain, base_local).
import json
locals_ = ["ann", "Ann.Example", "a+tag", "+tag", "a+b+c", "o'neil", "a.b", "x" * 64, "x" * 65, "jörg", "a b", ".a", "a.", "a..b",
           "a_b", "A#$&'*+-/=?^_`{|}~.z", "a\\b", "a,b", "a(b)", "a;b", "a:b", "a<b", "a>b", "a[b]", "", "a\u0000b", "a\tb"]
domains = ["example.com", "Example.COM.", "Bücher.example", "BÜCHER.example.", "xn--bcher-kva.example", "XN--BCHER-KVA.example",
           "faß.de", "ΣΊΣΥΦΟΣ.gr", "ς.example", "a‍b.example", "a‌b.example", "a­b.example", "ｅｘａｍｐｌｅ．ｃｏｍ",
           "例え.テスト", "例子。測試", "한국.kr", "İstanbul.tr", "ıstanbul.tr", "℡.example", "①.example", "😀.example",
           "xn--.example", "xn--a.example", "xn--zz-zzzz.example", "xn--abc-.example", "xn--bcher-kva-.example", "a--b.example",
           "ab--c.example", "xn--ls8h.example", "-a.example", "a-.example", "a_b.example", "a..b", ".", "", "..", "a.b.", "a.b..",
           "[192.0.2.1]", "192.0.2.1", "1.2.3", "localhost", "a" * 63 + ".example", "a" * 64 + ".example",
           ".".join(["b" * 63] * 4), ".".join(["b" * 63] * 3) + "." + "c" * 61, "é" * 300, "́a.example", "á.example",
           "ا.example", "aא.example", "א1.example", "1א.example", "אב.example", "a/b.example", "a:b.example", "a b.example",
           "A.EXAMPLE", "Ⅳ.example", "ǅ.example", "ﬁ.example", "Ⅷ.example", "a。b", "a．b", "a｡b",
           "xn--nxasmq6b.example", "xn--nxasmm1c.example", "xn--zca.example", "xn--ss-.example", "xn--0ca.example",
           "a\u0000b.example", "a%b.example", "a@b.example", "*.example", "a​.example", "﻿a.example", "a⁠.example",
           "mañana.com", "MAÑANA.com", "xn--maana-pta.com", "xn--MAANA-pta.com", "à.è", "xn--80ak6aa92e.com",
           "аррӏе.com", "xn--e1afmkfd.xn--p1ai", "пример.рф", "العربية.example"]
addresses = []
for l in locals_:
    for d in ["example.com", "Bücher.example."]:
        addresses.append(f"{l}@{d}")
for d in domains:
    addresses.append(f"ann@{d}")
addresses += ["a@b@c", "\"q\"@x", "\"a@b\"@x.example", "@r:a@b", "@r1,@r2:a@b.example", "a%b@c", "a!b@c", "b!a@c.example", "",
              "@b.example", "a@", "a", "a b@c.example", "a@c .example", "a@[192.0.2.1]", ".a@c.example", "a.@c.example",
              "a..b@c.example", "a@-c.example", "a@c..example", "a@c_d.example", "jörg@c.example", "x" * 64 + "@" + "b" * 63 + "." + "c" * 63 + "." + "d" * 50 + ".example",
              "x" * 64 + "@" + "e" * 20 + "." + "b" * 63 + "." + "c" * 63 + "." + "d" * 50 + ".example", "a" * 255, "a@" + "é" * 120 + ".example"]
json.dump({"addresses": addresses, "domains": domains + [l for l in locals_]}, open("inputs.json", "w"), ensure_ascii=False, indent=0)
