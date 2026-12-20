# 星穹运行时：PyTorch 2.16+ 移除 torch.jit.script 等符号的通用无害兼容垫片。
# 仅在目标属性缺失时按需补齐直通实现，绝不覆盖旧版 PyTorch 原生实现；未导入 torch 时零启动开销。
import builtins as _nx_builtins
import sys as _nx_sys
import types as _nx_types
import typing as _nx_typing


def _nexus_jit_passthrough(obj=None, *args, **kwargs):
    if obj is None or isinstance(obj, bool):
        return lambda target: target
    return obj


class _NexusJitFuture:
    def __init__(self, value):
        self._value = value

    def wait(self):
        return self._value


def _nexus_patch_torch_jit(torch_mod):
    if torch_mod is None:
        return torch_mod
    try:
        jit = getattr(torch_mod, "jit", None)
        if jit is None:
            jit = _nx_types.SimpleNamespace()
            setattr(torch_mod, "jit", jit)
        nn_mod = getattr(torch_mod, "nn", None)
        base_mod = getattr(nn_mod, "Module", object)
        shims = {
            "script": _nexus_jit_passthrough,
            "script_method": _nexus_jit_passthrough,
            "ignore": _nexus_jit_passthrough,
            "unused": _nexus_jit_passthrough,
            "export": _nexus_jit_passthrough,
            "interface": _nexus_jit_passthrough,
            "script_if_tracing": _nexus_jit_passthrough,
            "is_scripting": lambda: False,
            "is_tracing": lambda: False,
            "isinstance": lambda obj, target_type: _nx_builtins.isinstance(obj, target_type),
            "annotate": lambda _the_type, the_value: the_value,
            "Attribute": lambda value, _the_type=None: value,
            "Final": getattr(_nx_typing, "Final", _nx_typing.Any),
            "ScriptModule": base_mod,
            "RecursiveScriptModule": base_mod,
            "ScriptFunction": object,
            "trace": lambda func, *a, **kw: func,
            "trace_module": lambda mod, *a, **kw: mod,
            "fork": lambda fn, *a, **kw: _NexusJitFuture(fn(*a, **kw)),
            "wait": lambda fut: fut.wait() if hasattr(fut, "wait") else fut,
        }
        for attr, val in shims.items():
            if not hasattr(jit, attr):
                try:
                    setattr(jit, attr, val)
                except Exception:
                    pass
    except Exception:
        pass
    return torch_mod


class _NexusTorchLoaderProxy:
    def __init__(self, orig_loader):
        self._orig = orig_loader

    def __getattr__(self, name):
        return getattr(self._orig, name)

    def create_module(self, spec):
        fn = getattr(self._orig, "create_module", None)
        return fn(spec) if callable(fn) else None

    def exec_module(self, module):
        try:
            self._orig.exec_module(module)
        finally:
            try:
                module.__loader__ = self._orig
                if getattr(module, "__spec__", None) is not None:
                    module.__spec__.loader = self._orig
            except Exception:
                pass
        _nexus_patch_torch_jit(module)

    def load_module(self, fullname):
        mod = self._orig.load_module(fullname)
        try:
            mod.__loader__ = self._orig
            if getattr(mod, "__spec__", None) is not None:
                mod.__spec__.loader = self._orig
        except Exception:
            pass
        return _nexus_patch_torch_jit(mod)


class _NexusTorchCompatFinder:
    _nexus_torch_compat_marker = True

    def __init__(self):
        self._busy = False

    def find_spec(self, fullname, path, target=None):
        if fullname != "torch" or self._busy:
            return None
        self._busy = True
        try:
            seen_self = False
            for finder in list(_nx_sys.meta_path):
                if finder is self:
                    seen_self = True
                    continue
                if not seen_self:
                    continue
                find_spec = getattr(finder, "find_spec", None)
                if not callable(find_spec):
                    continue
                spec = find_spec(fullname, path, target)
                if spec is not None and spec.loader is not None and not isinstance(spec.loader, _NexusTorchLoaderProxy):
                    spec.loader = _NexusTorchLoaderProxy(spec.loader)
                    return spec
            return None
        finally:
            self._busy = False


def _nexus_install_torch_jit_compat():
    existing = _nx_sys.modules.get("torch")
    if existing is not None:
        _nexus_patch_torch_jit(existing)
    if not any(getattr(f, "_nexus_torch_compat_marker", False) for f in _nx_sys.meta_path):
        _nx_sys.meta_path.insert(0, _NexusTorchCompatFinder())


_nexus_install_torch_jit_compat()
