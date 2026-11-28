package CephStorage

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"time"
	"encoding/binary"

	"github.com/cespare/xxhash/v2"
	cephfs "github.com/ceph/go-ceph/cephfs"
)


type CephMount struct {
	CephMount *cephfs.MountInfo
}

type Storage interface {
	Read(path string) (io.ReadCloser, error)
	Write(path string, data []byte) (io.WriteCloser, error)
}

func (cm *CephMount) CephRead(path string) (io.ReadCloser, error) {
	return cm.CephMount.Open(path, os.O_RDONLY, 0)
}

func (cm *CephMount) CephWrite(path string) (io.WriteCloser, error) {
	if cm.CephMount == nil {
		return nil, errors.New("ceph mount is nil")
	}
	return cm.CephMount.Open(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
}

func tarTypeFlag(mode uint16) (byte, error) {
	const (
		sIfmt   = 0170000
		sIfreg  = 0100000
		sIfdir  = 0040000
		sIflnk  = 0120000
		sIfchr  = 0020000
		sIfblk  = 0060000
		sIfifo  = 0010000
		sIfsock = 0140000
	)

	fileType := mode & sIfmt
	switch fileType {
	case sIfreg:
		return tar.TypeReg, nil
	case sIfdir:
		return tar.TypeDir, nil
	case sIflnk:
		return tar.TypeSymlink, nil
	case sIfchr:
		return tar.TypeChar, nil
	case sIfblk:
		return tar.TypeBlock, nil
	case sIfifo:
		return tar.TypeFifo, nil
	case sIfsock:
		return 0, errors.ErrUnsupported
	default:
		return tar.TypeReg, nil
	}
}

func (cm *CephMount) CompressSubvolume(subvolPath string, version string) (uint64, []xxHashStruct, error) {

	archvDir := path.Join(subvolPath, "arch")
	errMd := cm.CephMount.MakeDir(archvDir, uint32(755))
	if errMd != nil {
		println("error on creating tarpath dir: ",archvDir,"with error: ", errMd.Error())
	}

	f, err:= cm.CephMount.Open(archvDir+"/"+version+".tar", os.O_CREATE, 0644)
	if err != nil {
		println("error opening tar file: ", err.Error())
		return 0, nil, err
	}
	f.Close()
	writer, errWrite := cm.CephWrite(archvDir+"/"+version+".tar")
	var countingWriter = countingWriter{writer: writer, c: 0}

	println("In compress, values are: ", subvolPath)
	if errWrite != nil {
		println("cephWrite error: ", errWrite.Error())
		return 0, nil, errors.New("Assigning a write object for the compressor failed")
	}
	println("entered tarify?")

	wrt := tar.NewWriter(&countingWriter)

	//slow call, takes a lot of time
	xxArr, err := cm.tarifyBfs(subvolPath, wrt, &countingWriter)
	if err != nil {
		println("Error in tarify top level", err.Error())
		return 0, nil, err
	}

	countingWriter.GetCount()

	println("wrote so many entries in xxArr: ", len(xxArr))
	if err := cm.serializeHashIndex(xxArr, archvDir + "/" + version + ".idx"); err != nil {
		return 0, nil, fmt.Errorf("serialize hash index: %w", err)
	}


	if err := wrt.Close(); err != nil {
		return 0, nil, fmt.Errorf("close tar writer: %w", err)
	}
	if err := writer.Close(); err != nil {
		return 0, nil, fmt.Errorf("close archive writer: %w", err)
	}

	println("left tarify")
	return countingWriter.GetCount(), xxArr, nil
}



type xxHashStruct struct {
		xxHashID [6]byte
		fileSize uint64
		recordLen uint64
		offsetPos uint64
		PathName string
		
}

// ended up being very weird, if a dir is met it skips to bottom level but it keeps BFS mechanics for normal files, it works so it does not matter
func (cm *CephMount) tarifyBfs(rootPath string, tarW *tar.Writer, writeRef *countingWriter) ([]xxHashStruct, error) {
	println("did compress call")
	if cm.CephMount == nil {
		return nil, fmt.Errorf("ceph mount is nil")
	}
	if rootPath == "" {
		return nil, fmt.Errorf("root path is empty")
	}
	if tarW == nil {
		return nil, fmt.Errorf("tar writer is nil")
	}

	var xxHashFastLookup []xxHashStruct


	var walk func(string) error
	walk = func(currentPath string) error {
		println("rec call")

		println("Opening directory: ", currentPath)
		dir, err := cm.CephMount.OpenDir(currentPath)
		if err != nil {
			return fmt.Errorf("open dir %q: %w", currentPath, err)
		}
		defer dir.Close()

		dir.RewindDir()
		for {
			entry, err := dir.ReadDir()
			if err != nil {
				return fmt.Errorf("read dir %q: %w", currentPath, err)
			}
			if entry == nil {
				break
			}

			if entry.Name() == "." || entry.Name() == ".."{
				continue
			}

			if currentPath == rootPath && entry.Name() == "arch" {
				continue
			}

			childPath := path.Join(currentPath, entry.Name())
			println("childPath: ", childPath)

			attrs, err := cm.CephMount.Statx(childPath, cephfs.StatxAllStats, cephfs.AtStatxDontSync)
			if err != nil {
				return fmt.Errorf("stat %q: %w", childPath, err)
			}
			mtime := time.Unix(attrs.Mtime.Sec, attrs.Mtime.Nsec)

			//do dirs at all need to have their entries written? Can i just get away with file header tracking? 
			//will implement just in case but i dont need this
			if entry.DType() == cephfs.DTypeDir {
				header := &tar.Header{
					Name:     childPath,
					Mode:     int64(attrs.Mode),
					Typeflag: tar.TypeDir,
					ModTime:  mtime,
				}

				if err := tarW.WriteHeader(header); err != nil {
					return fmt.Errorf("write dir header for %q: %w", childPath, err)
				}

				if err := walk(childPath); err != nil {
					return err
				}

				continue
			}

			file, err := cm.CephMount.Open(childPath, os.O_RDONLY, 0)
			if err != nil {
				return fmt.Errorf("open file %q: %w", childPath, err)
			}

			typeFlag, err := tarTypeFlag(attrs.Mode)
			if err != nil {
				file.Close()
				return fmt.Errorf("classify file type for %q: %w", childPath, err)
			}

			header := &tar.Header{
				Name:     childPath,
				Mode:     int64(attrs.Mode),
				Size:     int64(attrs.Size),
				Typeflag: typeFlag,
				ModTime:  mtime,
			}
			if err := tarW.WriteHeader(header); err != nil {
				file.Close()
				return fmt.Errorf("write file header for %q: %w", childPath, err)
			}

			xxHashFull := [8]byte{}
			binary.LittleEndian.PutUint64(xxHashFull[:], xxhash.Sum64String(childPath))
			xxHashTrunc := [6]byte{}
			copy(xxHashTrunc[:], xxHashFull[:6])

			var hashmapEnty xxHashStruct
			hashmapEnty = xxHashStruct{
				xxHashID: xxHashTrunc,
				fileSize: uint64(attrs.Size),
				offsetPos: writeRef.GetCount(),
				recordLen: uint64(len(childPath)),
				PathName: childPath,
			}
			xxHashFastLookup = append(xxHashFastLookup, hashmapEnty)

			file.Seek(0,io.SeekStart)

			if btsWrtn, err := io.CopyN(tarW, file, int64(attrs.Size)); err != nil {
				println("Copying")
				println("Bytes written: ", btsWrtn, "Bytes from stat: ", attrs.Size)
				file.Close()
				return fmt.Errorf("copy file contents for %q: %w", childPath, err)
			}

			if err := file.Close(); err != nil {
				return fmt.Errorf("close file %q: %w", childPath, err)
			}

		}

		return nil
	}

	return xxHashFastLookup, walk(rootPath)
}
