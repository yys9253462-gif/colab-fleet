"""真实目录和锁，只有不支持的硬链接和目录项换代由替身触发。"""
import errno, fcntl, io, os, runpy, sys, tempfile, unittest
from pathlib import Path
from unittest.mock import patch
module=runpy.run_path("save_remote_file.py")
class SaveTest(unittest.TestCase):
    def setUp(self):
        tmp=tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root=Path(tmp.name)
    def save(self,name,mode,method="_save_with_dir_fd"):
        with patch.object(sys,"stdin",io.TextIOWrapper(io.BytesIO(b"edited"))):
            module[method](str(self.root),name,6,mode,"")
    def test_cloud_volume(self):
        for method in ("_save_with_dir_fd","_save_fallback"):
            for version in ("new",""):
                for err in (errno.EPERM,errno.EXDEV,errno.ENOTSUP):
                    with self.subTest(method=method,version=version,err=err):
                        name=method+version+str(err)
                        file=self.root/name
                        with patch.object(os,"link",side_effect=OSError(err,"synthetic")):
                            self.save(name,version,method)
                            self.assertEqual(file.read_bytes(),b"edited")
                            with self.assertRaisesRegex(SystemExit,"VERSION_CONFLICT"):self.save(name,"new",method)
                            self.assertEqual(file.read_bytes(),b"edited")
        self.assertFalse(list(self.root.glob(".nexus-*")))
    def test_swap_without_version(self):
        file=self.root/"target"
        file.write_bytes(b"old")
        flock=fcntl.flock
        calls=[]
        def exchange(fd,op):
            if not calls:
                incoming=self.root/"other"
                incoming.write_bytes(b"first")
                incoming.replace(file)
            calls.append(op)
            return flock(fd,op)
        with patch.object(fcntl,"flock",exchange):self.save("target","")
        self.assertEqual(file.read_bytes(),b"edited")
        self.assertGreaterEqual(len(calls),2)
    def test_readonly_conflict(self):
        (self.root/"readonly").write_bytes(b"keep")
        real_open=os.open
        def denied(path,flags,*args,**kw):
            if path=="readonly" and flags&(os.O_WRONLY|os.O_RDWR):raise PermissionError
            return real_open(path,flags,*args,**kw)
        with patch.object(os,"open",denied):
            with self.assertRaisesRegex(SystemExit,"VERSION_CONFLICT"):self.save("readonly","new")
    def test_collision(self):
        def collision(*args,**kw):
            (self.root/"race").write_bytes(b"winner")
            raise OSError(errno.EPERM,"synthetic")
        with patch.object(os,"link",collision):
            with self.assertRaisesRegex(SystemExit,"VERSION_CONFLICT"):self.save("race","new")
        self.assertEqual((self.root/"race").read_bytes(),b"winner")
if __name__=="__main__":unittest.main()
