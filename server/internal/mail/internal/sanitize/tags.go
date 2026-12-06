package sanitize

// Tag lists copied from ammonia 4.2.4 (`is_svg_tag`, `is_mathml_tag`), used by the namespace check.

// svgTags is `is_svg_tag`.
var svgTags = map[string]bool{
	"a": true, "animate": true, "animateColor": true, "animateMotion": true, "animateTransform": true,
	"circle": true, "clipPath": true, "defs": true, "desc": true, "discard": true, "ellipse": true,
	"feBlend": true, "feColorMatrix": true, "feComponentTransfer": true, "feComposite": true,
	"feConvolveMatrix": true, "feDiffuseLighting": true, "feDisplacementMap": true, "feDistantLight": true,
	"feDropShadow": true, "feFlood": true, "feFuncA": true, "feFuncB": true, "feFuncG": true, "feFuncR": true,
	"feGaussianBlur": true, "feImage": true, "feMerge": true, "feMergeNode": true, "feMorphology": true,
	"feOffset": true, "fePointLight": true, "feSpecularLighting": true, "feSpotLight": true, "feTile": true,
	"feTurbulence": true, "filter": true, "foreignObject": true, "g": true, "image": true, "line": true,
	"linearGradient": true, "marker": true, "mask": true, "metadata": true, "mpath": true, "path": true,
	"pattern": true, "polygon": true, "polyline": true, "radialGradient": true, "rect": true, "script": true,
	"set": true, "stop": true, "style": true, "svg": true, "switch": true, "symbol": true, "text": true,
	"textPath": true, "title": true, "tspan": true, "use": true, "view": true,
}

// mathMLTags is `is_mathml_tag`.
var mathMLTags = map[string]bool{
	"abs": true, "and": true, "annotation": true, "annotation-xml": true, "apply": true, "approx": true,
	"arccos": true, "arccosh": true, "arccot": true, "arccoth": true, "arccsc": true, "arccsch": true,
	"arcsec": true, "arcsech": true, "arcsin": true, "arcsinh": true, "arctan": true, "arctanh": true,
	"arg": true, "bind": true, "bvar": true, "card": true, "cartesianproduct": true, "cbytes": true,
	"ceiling": true, "cerror": true, "ci": true, "cn": true, "codomain": true, "complexes": true,
	"compose": true, "condition": true, "conjugate": true, "cos": true, "cosh": true, "cot": true, "coth": true,
	"cs": true, "csc": true, "csch": true, "csymbol": true, "curl": true, "declare": true, "degree": true,
	"determinant": true, "diff": true, "divergence": true, "divide": true, "domain": true,
	"domainofapplication": true, "emptyset": true, "eq": true, "equivalent": true, "eulergamma": true,
	"exists": true, "exp": true, "exponentiale": true, "factorial": true, "factorof": true, "false": true,
	"floor": true, "fn": true, "forall": true, "gcd": true, "geq": true, "grad": true, "gt": true,
	"ident": true, "image": true, "imaginary": true, "imaginaryi": true, "implies": true, "in": true,
	"infinity": true, "int": true, "integers": true, "intersect": true, "interval": true, "inverse": true,
	"lambda": true, "laplacian": true, "lcm": true, "leq": true, "limit": true, "list": true, "ln": true,
	"log": true, "logbase": true, "lowlimit": true, "lt": true, "maction": true, "maligngroup": true,
	"malignmark": true, "math": true, "matrix": true, "matrixrow": true, "max": true, "mean": true,
	"median": true, "menclose": true, "merror": true, "mfenced": true, "mfrac": true, "mglyph": true,
	"mi": true, "min": true, "minus": true, "mlabeledtr": true, "mlongdiv": true, "mmultiscripts": true,
	"mn": true, "mo": true, "mode": true, "moment": true, "momentabout": true, "mover": true, "mpadded": true,
	"mphantom": true, "mprescripts": true, "mroot": true, "mrow": true, "ms": true, "mscarries": true,
	"mscarry": true, "msgroup": true, "msline": true, "mspace": true, "msqrt": true, "msrow": true,
	"mstack": true, "mstyle": true, "msub": true, "msubsup": true, "msup": true, "mtable": true, "mtd": true,
	"mtext": true, "mtr": true, "munder": true, "munderover": true, "naturalnumbers": true, "neq": true,
	"none": true, "not": true, "notanumber": true, "notin": true, "notprsubset": true, "notsubset": true,
	"or": true, "otherwise": true, "outerproduct": true, "partialdiff": true, "pi": true, "piece": true,
	"piecewise": true, "plus": true, "power": true, "primes": true, "product": true, "prsubset": true,
	"quotient": true, "rationals": true, "real": true, "reals": true, "reln": true, "rem": true, "root": true,
	"scalarproduct": true, "sdev": true, "sec": true, "sech": true, "selector": true, "semantics": true,
	"sep": true, "set": true, "setdiff": true, "share": true, "sin": true, "sinh": true, "span": true,
	"subset": true, "sum": true, "tan": true, "tanh": true, "tendsto": true, "times": true, "transpose": true,
	"true": true, "union": true, "uplimit": true, "variance": true, "vector": true, "vectorproduct": true,
	"xor": true,
}
