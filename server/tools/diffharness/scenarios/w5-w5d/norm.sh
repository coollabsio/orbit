#!/bin/bash
sed -E 's#/tmp/w5/d/seq-[a-z]+-(rust|go)#<dir>#g; s/go_w5d_seq_(rust|go)/go_w5d_seq_X/g; s/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/<uuid>/g; s/token=[A-Za-z0-9_-]{20,}/token=<tok>/g; s#(/recover[^ ]*)[A-Za-z0-9_-]{30,}#\1<tok>#g; s/[0-9]{4}-[0-9]{2}-[0-9]{2}[T ][0-9:.]+Z?/<ts>/g' "$1"
