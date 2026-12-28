# Runs inside the sandbox, beside the project. Input: [{"file": "pkg.payments", "make": "m.Client(...)"}].
# Output: every function found in the module, or in the object that "make" builds, with a schema for each parameter.
import base64, dataclasses, decimal, enum, gzip, importlib, inspect, json, re, sys, types, typing

found, errors, seen = [], [], set()


def where(t):
    return f"{t.__module__}:{t.__qualname__}"


def schema(t, depth=0):
    if isinstance(t, str):
        low = t.lower()
        for k, v in {"decimal": "decimal", "int": "integer", "float": "number", "str": "string", "bool": "boolean"}.items():
            if k in low:
                return {"type": v}
        return {}
    if t in (inspect.Parameter.empty, None, typing.Any) or depth > 4:
        return {}
    o, a = typing.get_origin(t), typing.get_args(t)
    if o is typing.Annotated:
        return schema(a[0], depth)
    if o is typing.Literal:
        return {"enum": list(a)}
    if o in (typing.Union, types.UnionType):
        a = [x for x in a if x is not type(None)]
        return schema(a[0], depth) if a else {}
    if o in (list, tuple, set) or getattr(o, "__name__", "") in ("Sequence", "Iterable", "List"):
        return {"type": "array", "items": schema(a[0], depth + 1) if a else {"type": "string"}}
    if o is dict or t is dict:
        return {"type": "object"}
    if not isinstance(t, type):
        return {}
    if issubclass(t, enum.Enum):
        return {"enum": [x.value for x in t], "x-class": where(t)}
    if issubclass(t, bool):
        return {"type": "boolean"}
    if issubclass(t, decimal.Decimal):
        return {"type": "decimal"}
    for k, v in ((int, "integer"), (float, "number"), (str, "string")):
        if issubclass(t, k):
            return {"type": v}
    if hasattr(t, "model_fields"):
        f = t.model_fields
        return {"type": "object", "x-class": where(t), "properties": {k: schema(v.annotation, depth + 1) for k, v in f.items()}, "required": [k for k, v in f.items() if v.is_required()]}
    if dataclasses.is_dataclass(t):
        try:
            hints = typing.get_type_hints(t)
        except Exception:
            hints = {}
        f = [x for x in dataclasses.fields(t) if x.init]
        return {"type": "object", "x-class": where(t), "properties": {x.name: schema(hints.get(x.name, x.type), depth + 1) for x in f},
                "required": [x.name for x in f if x.default is dataclasses.MISSING and x.default_factory is dataclasses.MISSING]}
    if hasattr(t, "__required_keys__"):
        return {"type": "object", "properties": {k: schema(v, depth + 1) for k, v in typing.get_type_hints(t).items()}, "required": sorted(t.__required_keys__)}
    return {"x-unknown": where(t)}


def signature(f, skip):
    try:
        hints = typing.get_type_hints(f)
    except Exception:
        hints = {}
    out = []
    for i, x in enumerate(inspect.signature(f).parameters.values()):
        if i == 0 and skip or x.kind in (x.VAR_POSITIONAL, x.VAR_KEYWORD):
            continue
        d = x.default
        out.append({"name": x.name, "schema": schema(hints.get(x.name, x.annotation)), "required": d is x.empty, "positional": x.kind == x.POSITIONAL_ONLY})
    return out


def source(f):
    try:
        return inspect.getsource(f)[:6000]
    except Exception:
        return ""


def look(i, path, v, depth, home):
    if len(found) > 600 or depth > 2:
        return
    for n in dir(v):
        if n.startswith("_"):
            continue
        try:
            x = getattr(v, n)
        except Exception:
            continue
        at = f"{path}.{n}" if path else n
        if (inspect.isclass(x) or inspect.isroutine(x) and not inspect.ismethod(x)) and depth == 0:
            if id(x) in seen:  # the same thing under another module's name
                continue
            seen.add(id(x))
        near = str(getattr(x, "__module__", "")).split(".")[0] == home
        try:
            if inspect.isclass(x):
                if near and depth == 0:
                    found.append({"i": i, "path": at, "cls": True, "params": signature(x, False), "src": source(x), "methods": [k for k in dir(x) if not k.startswith("_")]})
            elif inspect.isroutine(x) or hasattr(x, "__wrapped__"):
                if near:
                    found.append({"i": i, "path": at, "params": signature(x, False), "src": source(x), "doc": (x.__doc__ or "")[:600]})
            elif near and hasattr(x, "__dict__") and not inspect.ismodule(x) and path == "" and depth < 2:
                look(i, at, x, depth + 1, home)
        except Exception:
            continue


for i, x in enumerate(json.loads(sys.argv[1])):
    try:
        m = importlib.import_module(x["file"])
        look(i, "", eval(x["make"], {"m": m, "D": decimal.Decimal, "importlib": importlib}) if x.get("make") else m, 0, x["file"].split(".")[0])
    except BaseException as e:
        errors.append(f"{x['file']}: {type(e).__name__}: {e}"[:500])
# The log of a history holds 64 KB, so the sources share a budget, and what looks like money comes first.
left = 120000
for f in sorted(found, key=lambda f: -bool(re.search("refund|transfer|payout|charge|pay|disburs|captur", f["path"], re.I)) - 2 * bool(re.search(r"\.create\(|/v\d/|\.post\(", f["src"]))):
    f["src"] = f["src"][: max(0, min(left, 4000))]
    left -= len(f["src"])
sys.stdout.write("\n<<pays-once:" + base64.b64encode(gzip.compress(json.dumps({"found": found, "errors": errors}, default=str).encode())).decode() + ">>\n")
