package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	nullVersionID          = "null"
	maxVersioningConfigLen = 4 << 10
)

type versioningStatus string

const (
	versioningUnversioned versioningStatus = ""
	versioningEnabled     versioningStatus = "Enabled"
	versioningSuspended   versioningStatus = "Suspended"
)

var (
	errNoSuchVersion       = errors.New("version does not exist")
	errDeleteMarkerVersion = errors.New("version is a delete marker")
	errMalformedXML        = errors.New("malformed XML")

	versionIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// validVersionID accepts only identifiers Tinio can generate. Version IDs are
// used in file names, so this check also prevents path traversal.
func validVersionID(id string) bool {
	return id == nullVersionID || versionIDPattern.MatchString(id)
}

func (i objectInfo) versionName() string {
	if i.VersionID == "" {
		return nullVersionID
	}
	return i.VersionID
}

func (i objectInfo) sequence() int64 {
	if i.Seq != 0 {
		return i.Seq
	}
	return i.Modified.UnixNano()
}

// nextSeq returns a strictly increasing nanosecond timestamp, which orders
// versions of a key and provides the sortable prefix of generated version IDs.
func (s *store) nextSeq() int64 {
	s.seqMu.Lock()
	defer s.seqMu.Unlock()
	now := time.Now().UnixNano()
	if now <= s.lastSeq {
		now = s.lastSeq + 1
	}
	s.lastSeq = now
	return now
}

func newVersionID(seq int64) (string, error) {
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%016x%s", uint64(seq), hex.EncodeToString(random[:])), nil
}

func (s *store) keyLock(bucket, key string) *sync.RWMutex {
	sum := sha256.Sum256([]byte(bucket + "\x00" + key))
	return &s.keyLocks[sum[0]]
}

type storedVersioning struct {
	Status versioningStatus `json:"status"`
}

func (s *store) versioningPath(bucket string) string {
	return filepath.Join(s.bucketPath(bucket), "versioning.json")
}

func (s *store) versioningStatus(bucket string) (versioningStatus, error) {
	raw, err := os.ReadFile(s.versioningPath(bucket))
	if errors.Is(err, os.ErrNotExist) {
		return versioningUnversioned, nil
	}
	if err != nil {
		return versioningUnversioned, err
	}
	var stored storedVersioning
	if err := json.Unmarshal(raw, &stored); err != nil {
		return versioningUnversioned, fmt.Errorf("read versioning configuration: %w", err)
	}
	switch stored.Status {
	case versioningEnabled, versioningSuspended:
		return stored.Status, nil
	}
	return versioningUnversioned, fmt.Errorf("invalid stored versioning status %q", stored.Status)
}

func (s *store) setVersioningStatus(bucket string, status versioningStatus) error {
	if !s.bucketExists(bucket) {
		return errNoSuchBucket
	}
	if status != versioningEnabled && status != versioningSuspended {
		return errMalformedXML
	}
	data, err := json.Marshal(storedVersioning{Status: status})
	if err != nil {
		return err
	}
	return writeAtomic(s.versioningPath(bucket), data)
}

// Version layout. The current version of a key keeps the original
// objects/ + metadata/ slot (see objectPaths), so unversioned buckets and
// listings behave as before. Non-current versions and delete markers are moved
// to versions/<shard>/<sha256-of-key>/<versionID>.{json,data}.
//
// Invariant: when the current slot is occupied it holds the latest version.
// When it is empty, the latest version is either the newest archived delete
// marker or the key does not exist.

func (s *store) versionDir(bucket, key string) string {
	sum := sha256.Sum256([]byte(key))
	name := hex.EncodeToString(sum[:])
	return filepath.Join(s.bucketPath(bucket), "versions", name[:2], name)
}

func versionFiles(dir, versionID string) (dataPath, metadataPath string) {
	return filepath.Join(dir, versionID+".data"), filepath.Join(dir, versionID+".json")
}

func readInfoFile(path string) (objectInfo, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return objectInfo{}, err
	}
	var info objectInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return objectInfo{}, err
	}
	return info, nil
}

func (s *store) readCurrent(bucket, key string) (objectInfo, bool, error) {
	_, metadataPath := s.objectPaths(bucket, key)
	info, err := readInfoFile(metadataPath)
	if errors.Is(err, os.ErrNotExist) {
		return objectInfo{}, false, nil
	}
	if err != nil {
		return objectInfo{}, false, err
	}
	if info.Key != key {
		return objectInfo{}, false, nil
	}
	return info, true, nil
}

func (s *store) readArchived(bucket, key, versionID string) (objectInfo, bool, error) {
	_, metadataPath := versionFiles(s.versionDir(bucket, key), versionID)
	info, err := readInfoFile(metadataPath)
	if errors.Is(err, os.ErrNotExist) {
		return objectInfo{}, false, nil
	}
	if err != nil {
		return objectInfo{}, false, err
	}
	if info.Key != key {
		return objectInfo{}, false, nil
	}
	return info, true, nil
}

// archivedVersions returns a key's archived versions, newest first.
func (s *store) archivedVersions(bucket, key string) ([]objectInfo, error) {
	dir := s.versionDir(bucket, key)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	versions := make([]objectInfo, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, err := readInfoFile(filepath.Join(dir, entry.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read version metadata %s: %w", entry.Name(), err)
		}
		if info.Key == key {
			versions = append(versions, info)
		}
	}
	sort.Slice(versions, func(i, j int) bool {
		if versions[i].sequence() != versions[j].sequence() {
			return versions[i].sequence() > versions[j].sequence()
		}
		return versions[i].versionName() > versions[j].versionName()
	})
	return versions, nil
}

// archiveCurrent moves the current version into the versions tree.
func (s *store) archiveCurrent(bucket, key string, current objectInfo) error {
	versionID := current.versionName()
	if !validVersionID(versionID) {
		return fmt.Errorf("invalid stored version ID %q", versionID)
	}
	dir := s.versionDir(bucket, key)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return err
	}
	archiveData, archiveMetadata := versionFiles(dir, versionID)
	metadata, err := json.Marshal(current)
	if err != nil {
		return err
	}
	if err := writeAtomic(archiveMetadata, metadata); err != nil {
		return err
	}
	dataPath, metadataPath := s.objectPaths(bucket, key)
	if err := os.Rename(dataPath, archiveData); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(metadataPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *store) writeDeleteMarker(bucket, key string, marker objectInfo) error {
	dir := s.versionDir(bucket, key)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return err
	}
	metadata, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	_, metadataPath := versionFiles(dir, marker.versionName())
	return writeAtomic(metadataPath, metadata)
}

func (s *store) removeArchived(bucket, key, versionID string) error {
	dir := s.versionDir(bucket, key)
	dataPath, metadataPath := versionFiles(dir, versionID)
	if err := os.Remove(dataPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(metadataPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = os.Remove(dir)
	return nil
}

func (s *store) removeCurrent(bucket, key string) error {
	dataPath, metadataPath := s.objectPaths(bucket, key)
	if err := os.Remove(dataPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(metadataPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// promoteLatest restores the invariant after a permanent version deletion: if
// nothing is current and the newest remaining version is a real object, it
// becomes current again. A newest delete marker keeps the key deleted.
func (s *store) promoteLatest(bucket, key string) error {
	_, hasCurrent, err := s.readCurrent(bucket, key)
	if err != nil || hasCurrent {
		return err
	}
	archived, err := s.archivedVersions(bucket, key)
	if err != nil || len(archived) == 0 {
		return err
	}
	latest := archived[0]
	if latest.DeleteMarker {
		return nil
	}
	dataPath, metadataPath := s.objectPaths(bucket, key)
	if err := os.MkdirAll(filepath.Dir(dataPath), 0750); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(metadataPath), 0750); err != nil {
		return err
	}
	archiveData, _ := versionFiles(s.versionDir(bucket, key), latest.versionName())
	if err := os.Rename(archiveData, dataPath); err != nil {
		return err
	}
	metadata, err := json.Marshal(latest)
	if err != nil {
		return err
	}
	if err := writeAtomic(metadataPath, metadata); err != nil {
		return err
	}
	return s.removeArchived(bucket, key, latest.versionName())
}

// commitObject publishes a fully written temporary data file as the new
// current version of key, archiving what it replaces when versioning requires.
func (s *store) commitObject(bucket, key, tempData string, info objectInfo) (objectInfo, error) {
	status, err := s.versioningStatus(bucket)
	if err != nil {
		return objectInfo{}, err
	}
	lock := s.keyLock(bucket, key)
	lock.Lock()
	defer lock.Unlock()

	dataPath, metadataPath := s.objectPaths(bucket, key)
	seq := s.nextSeq()
	info.Seq = seq
	info.Modified = time.Unix(0, seq).UTC()
	info.Versioned = status != versioningUnversioned
	if status == versioningEnabled {
		versionID, err := newVersionID(seq)
		if err != nil {
			return objectInfo{}, err
		}
		info.VersionID = versionID
	}
	if status != versioningUnversioned {
		current, hasCurrent, err := s.readCurrent(bucket, key)
		if err != nil {
			return objectInfo{}, err
		}
		if hasCurrent && (status == versioningEnabled || current.VersionID != "") {
			if err := s.archiveCurrent(bucket, key, current); err != nil {
				return objectInfo{}, err
			}
		}
		if status == versioningSuspended {
			// The new null version replaces any earlier null version or marker.
			if err := s.removeArchived(bucket, key, nullVersionID); err != nil {
				return objectInfo{}, err
			}
		}
	}
	metadata, err := json.Marshal(info)
	if err != nil {
		return objectInfo{}, err
	}
	if err := os.Rename(tempData, dataPath); err != nil {
		return objectInfo{}, err
	}
	if err := writeAtomic(metadataPath, metadata); err != nil {
		return objectInfo{}, err
	}
	return info, nil
}

// getObjectVersion opens the latest version of key, or a specific version when
// versionID is set. When the latest version is a delete marker it returns
// errNoSuchKey together with the marker's info; a specific delete marker yields
// errDeleteMarkerVersion.
func (s *store) getObjectVersion(bucket, key, versionID string) (objectInfo, *os.File, error) {
	if versionID != "" && !validVersionID(versionID) {
		return objectInfo{}, nil, errInvalidArgument
	}
	status, err := s.versioningStatus(bucket)
	if err != nil {
		return objectInfo{}, nil, err
	}
	lock := s.keyLock(bucket, key)
	lock.RLock()
	defer lock.RUnlock()

	current, hasCurrent, err := s.readCurrent(bucket, key)
	if err != nil {
		return objectInfo{}, nil, err
	}
	if hasCurrent && (versionID == "" || current.versionName() == versionID) {
		current.Versioned = status != versioningUnversioned
		dataPath, _ := s.objectPaths(bucket, key)
		body, err := os.Open(dataPath)
		if errors.Is(err, os.ErrNotExist) {
			return objectInfo{}, nil, errNoSuchKey
		}
		if err != nil {
			return objectInfo{}, nil, err
		}
		return current, body, nil
	}
	if versionID == "" {
		archived, err := s.archivedVersions(bucket, key)
		if err != nil {
			return objectInfo{}, nil, err
		}
		if len(archived) > 0 && archived[0].DeleteMarker {
			marker := archived[0]
			marker.Versioned = true
			return marker, nil, errNoSuchKey
		}
		return objectInfo{}, nil, errNoSuchKey
	}

	info, found, err := s.readArchived(bucket, key, versionID)
	if err != nil {
		return objectInfo{}, nil, err
	}
	if !found {
		return objectInfo{}, nil, errNoSuchVersion
	}
	info.Versioned = true
	if info.DeleteMarker {
		return info, nil, errDeleteMarkerVersion
	}
	archiveData, _ := versionFiles(s.versionDir(bucket, key), versionID)
	body, err := os.Open(archiveData)
	if errors.Is(err, os.ErrNotExist) {
		return objectInfo{}, nil, errNoSuchVersion
	}
	if err != nil {
		return objectInfo{}, nil, err
	}
	return info, body, nil
}

type deleteResult struct {
	// VersionID is the wire version identifier ("null" for the null version);
	// it is empty when the response should not carry a version header.
	VersionID    string
	DeleteMarker bool
}

// deleteObject deletes key. Without versionID, an unversioned bucket loses the
// object permanently while a versioned bucket gains a delete marker. With
// versionID, exactly that version or delete marker is removed permanently.
func (s *store) deleteObject(bucket, key, versionID string) (deleteResult, error) {
	if versionID != "" && !validVersionID(versionID) {
		return deleteResult{}, errInvalidArgument
	}
	status, err := s.versioningStatus(bucket)
	if err != nil {
		return deleteResult{}, err
	}
	lock := s.keyLock(bucket, key)
	lock.Lock()
	defer lock.Unlock()

	if versionID != "" {
		return s.deleteVersion(bucket, key, versionID)
	}
	if status == versioningUnversioned {
		return deleteResult{}, s.removeCurrent(bucket, key)
	}

	current, hasCurrent, err := s.readCurrent(bucket, key)
	if err != nil {
		return deleteResult{}, err
	}
	seq := s.nextSeq()
	marker := objectInfo{Key: key, DeleteMarker: true, Seq: seq, Modified: time.Unix(0, seq).UTC()}
	if status == versioningEnabled {
		marker.VersionID, err = newVersionID(seq)
		if err != nil {
			return deleteResult{}, err
		}
		if hasCurrent {
			if err := s.archiveCurrent(bucket, key, current); err != nil {
				return deleteResult{}, err
			}
		}
	} else {
		// Suspended: the marker is the null version and replaces any earlier one.
		if hasCurrent {
			if current.VersionID == "" {
				err = s.removeCurrent(bucket, key)
			} else {
				err = s.archiveCurrent(bucket, key, current)
			}
			if err != nil {
				return deleteResult{}, err
			}
		}
		if err := s.removeArchived(bucket, key, nullVersionID); err != nil {
			return deleteResult{}, err
		}
	}
	if err := s.writeDeleteMarker(bucket, key, marker); err != nil {
		return deleteResult{}, err
	}
	return deleteResult{VersionID: marker.versionName(), DeleteMarker: true}, nil
}

func (s *store) deleteVersion(bucket, key, versionID string) (deleteResult, error) {
	current, hasCurrent, err := s.readCurrent(bucket, key)
	if err != nil {
		return deleteResult{}, err
	}
	var removed objectInfo
	if hasCurrent && current.versionName() == versionID {
		removed = current
		if err := s.removeCurrent(bucket, key); err != nil {
			return deleteResult{}, err
		}
	} else {
		archived, found, err := s.readArchived(bucket, key, versionID)
		if err != nil {
			return deleteResult{}, err
		}
		if !found {
			// Deleting a version that does not exist succeeds, as in S3.
			return deleteResult{VersionID: versionID}, nil
		}
		removed = archived
		if err := s.removeArchived(bucket, key, versionID); err != nil {
			return deleteResult{}, err
		}
	}
	if err := s.promoteLatest(bucket, key); err != nil {
		return deleteResult{}, err
	}
	return deleteResult{VersionID: versionID, DeleteMarker: removed.DeleteMarker}, nil
}

// hasJSONFile reports whether any .json file exists below root.
func hasJSONFile(root string) (bool, error) {
	found := false
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found, err
}

func walkInfoFiles(root string, visit func(objectInfo)) error {
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			return nil
		}
		info, err := readInfoFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read object metadata %s: %w", path, err)
		}
		visit(info)
		return nil
	})
}

type versionRecord struct {
	info      objectInfo
	isCurrent bool
}

type versionListOptions struct {
	prefix          string
	delimiter       string
	keyMarker       string
	versionIDMarker string
	maxKeys         int
}

func (s *store) collectVersions(bucket, prefix string) ([]versionRecord, error) {
	records := make([]versionRecord, 0)
	seen := make(map[string]bool)
	base := s.bucketPath(bucket)
	err := walkInfoFiles(filepath.Join(base, "metadata"), func(info objectInfo) {
		if strings.HasPrefix(info.Key, prefix) {
			seen[info.Key+"\x00"+info.versionName()] = true
			records = append(records, versionRecord{info: info, isCurrent: true})
		}
	})
	if err != nil {
		return nil, err
	}
	err = walkInfoFiles(filepath.Join(base, "versions"), func(info objectInfo) {
		if strings.HasPrefix(info.Key, prefix) && !seen[info.Key+"\x00"+info.versionName()] {
			records = append(records, versionRecord{info: info})
		}
	})
	if err != nil {
		return nil, err
	}
	// The current record is the latest by invariant, regardless of clock skew.
	sort.Slice(records, func(i, j int) bool {
		a, b := records[i], records[j]
		if a.info.Key != b.info.Key {
			return a.info.Key < b.info.Key
		}
		if a.isCurrent != b.isCurrent {
			return a.isCurrent
		}
		if a.info.sequence() != b.info.sequence() {
			return a.info.sequence() > b.info.sequence()
		}
		return a.info.versionName() > b.info.versionName()
	})
	return records, nil
}

func (s *store) listObjectVersions(bucket string, options versionListOptions) (listVersionsResult, error) {
	records, err := s.collectVersions(bucket, options.prefix)
	if err != nil {
		return listVersionsResult{}, err
	}
	result := listVersionsResult{
		Name:            bucket,
		Prefix:          options.prefix,
		KeyMarker:       options.keyMarker,
		VersionIdMarker: options.versionIDMarker,
		Delimiter:       options.delimiter,
		MaxKeys:         options.maxKeys,
	}
	if options.maxKeys == 0 {
		return result, nil
	}

	// A key marker that is a common prefix from the previous page skips every
	// key beneath that prefix.
	markerPrefix := ""
	if options.delimiter != "" && options.versionIDMarker == "" &&
		strings.HasPrefix(options.keyMarker, options.prefix) {
		rest := options.keyMarker[len(options.prefix):]
		if index := strings.Index(rest, options.delimiter); index >= 0 && index+len(options.delimiter) == len(rest) {
			markerPrefix = options.keyMarker
		}
	}

	markerPassed := options.keyMarker == ""
	versionMarkerSeen := false
	emitted := 0
	lastPrefix := ""
	lastKey, lastVersion := "", ""
	for index, record := range records {
		key := record.info.Key
		if !markerPassed {
			if key > options.keyMarker {
				markerPassed = true
			} else if key < options.keyMarker || options.versionIDMarker == "" {
				continue
			} else if !versionMarkerSeen {
				versionMarkerSeen = record.info.versionName() == options.versionIDMarker
				continue
			}
		}
		if markerPrefix != "" && strings.HasPrefix(key, markerPrefix) {
			continue
		}
		if options.delimiter != "" {
			rest := key[len(options.prefix):]
			if position := strings.Index(rest, options.delimiter); position >= 0 {
				commonPrefixValue := options.prefix + rest[:position+len(options.delimiter)]
				if commonPrefixValue == lastPrefix {
					continue
				}
				if emitted == options.maxKeys {
					result.IsTruncated = true
					break
				}
				lastPrefix = commonPrefixValue
				result.CommonPrefixes = append(result.CommonPrefixes, commonPrefix{Prefix: commonPrefixValue})
				emitted++
				lastKey, lastVersion = commonPrefixValue, ""
				continue
			}
		}
		if emitted == options.maxKeys {
			result.IsTruncated = true
			break
		}
		isLatest := index == 0 || records[index-1].info.Key != key
		if record.info.DeleteMarker {
			result.DeleteMarkers = append(result.DeleteMarkers, deleteMarkerEntry{
				Key:          key,
				VersionID:    record.info.versionName(),
				IsLatest:     isLatest,
				LastModified: record.info.Modified.UTC(),
			})
		} else {
			result.Versions = append(result.Versions, versionEntry{
				Key:          key,
				VersionID:    record.info.versionName(),
				IsLatest:     isLatest,
				LastModified: record.info.Modified.UTC(),
				ETag:         `"` + record.info.ETag + `"`,
				Size:         record.info.Size,
				StorageClass: "STANDARD",
			})
		}
		emitted++
		lastKey, lastVersion = key, record.info.versionName()
	}
	if result.IsTruncated {
		result.NextKeyMarker = lastKey
		result.NextVersionIdMarker = lastVersion
	}
	return result, nil
}

type versioningConfiguration struct {
	XMLName   xml.Name `xml:"VersioningConfiguration"`
	Namespace string   `xml:"xmlns,attr,omitempty"`
	Status    string   `xml:"Status,omitempty"`
	MfaDelete string   `xml:"MfaDelete,omitempty"`
}

type listVersionsResult struct {
	XMLName             xml.Name            `xml:"ListVersionsResult"`
	Name                string              `xml:"Name"`
	Prefix              string              `xml:"Prefix"`
	KeyMarker           string              `xml:"KeyMarker"`
	VersionIdMarker     string              `xml:"VersionIdMarker"`
	NextKeyMarker       string              `xml:"NextKeyMarker,omitempty"`
	NextVersionIdMarker string              `xml:"NextVersionIdMarker,omitempty"`
	Delimiter           string              `xml:"Delimiter,omitempty"`
	MaxKeys             int                 `xml:"MaxKeys"`
	IsTruncated         bool                `xml:"IsTruncated"`
	Versions            []versionEntry      `xml:"Version"`
	DeleteMarkers       []deleteMarkerEntry `xml:"DeleteMarker"`
	CommonPrefixes      []commonPrefix      `xml:"CommonPrefixes,omitempty"`
}

type versionEntry struct {
	Key          string    `xml:"Key"`
	VersionID    string    `xml:"VersionId"`
	IsLatest     bool      `xml:"IsLatest"`
	LastModified time.Time `xml:"LastModified"`
	ETag         string    `xml:"ETag"`
	Size         int64     `xml:"Size"`
	StorageClass string    `xml:"StorageClass"`
}

type deleteMarkerEntry struct {
	Key          string    `xml:"Key"`
	VersionID    string    `xml:"VersionId"`
	IsLatest     bool      `xml:"IsLatest"`
	LastModified time.Time `xml:"LastModified"`
}

func readVersioningConfiguration(body io.Reader) (versioningStatus, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxVersioningConfigLen+1))
	if err != nil {
		return versioningUnversioned, err
	}
	if len(raw) > maxVersioningConfigLen {
		return versioningUnversioned, errMalformedXML
	}
	var config versioningConfiguration
	if err := xml.Unmarshal(raw, &config); err != nil {
		return versioningUnversioned, errMalformedXML
	}
	if config.XMLName.Local != "VersioningConfiguration" ||
		(config.XMLName.Space != "" && config.XMLName.Space != s3XMLNamespace) {
		return versioningUnversioned, errMalformedXML
	}
	switch config.MfaDelete {
	case "", "Disabled":
	case "Enabled":
		return versioningUnversioned, errNotImplemented
	default:
		return versioningUnversioned, errMalformedXML
	}
	switch status := versioningStatus(config.Status); status {
	case versioningEnabled, versioningSuspended:
		return status, nil
	}
	return versioningUnversioned, errMalformedXML
}

func (h *s3Handler) handleBucketVersioning(w http.ResponseWriter, r *http.Request, bucket string) {
	if !h.store.bucketExists(bucket) {
		writeS3Error(w, errNoSuchBucket)
		return
	}
	switch r.Method {
	case http.MethodPut:
		status, err := readVersioningConfiguration(r.Body)
		if err != nil {
			if errors.Is(err, errPayloadHash) {
				writeS3Error(w, errBadDigest)
			} else if errors.Is(err, errMalformedXML) || errors.Is(err, errNotImplemented) {
				writeS3Error(w, err)
			} else {
				log.Printf("read versioning configuration: %v", err)
				writeS3Error(w, errInternal)
			}
			return
		}
		if err := h.store.setVersioningStatus(bucket, status); err != nil {
			if errors.Is(err, errNoSuchBucket) {
				writeS3Error(w, errNoSuchBucket)
			} else {
				log.Printf("save versioning configuration: %v", err)
				writeS3Error(w, errInternal)
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		status, err := h.store.versioningStatus(bucket)
		if err != nil {
			log.Printf("read versioning configuration: %v", err)
			writeS3Error(w, errInternal)
			return
		}
		writeXML(w, http.StatusOK, versioningConfiguration{
			Namespace: s3XMLNamespace,
			Status:    string(status),
		})
	default:
		writeS3Error(w, errMethodNotAllowed)
	}
}

func (h *s3Handler) listObjectVersions(w http.ResponseWriter, r *http.Request, bucket string) {
	if r.Method != http.MethodGet {
		writeS3Error(w, errMethodNotAllowed)
		return
	}
	if !h.store.bucketExists(bucket) {
		writeS3Error(w, errNoSuchBucket)
		return
	}
	query := r.URL.Query()
	maxKeys := 1000
	if raw := query.Get("max-keys"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 || parsed > 1000 {
			writeS3Error(w, errInvalidArgument)
			return
		}
		maxKeys = parsed
	}
	versionIDMarker := query.Get("version-id-marker")
	if versionIDMarker != "" && (query.Get("key-marker") == "" || !validVersionID(versionIDMarker)) {
		writeS3Error(w, errInvalidArgument)
		return
	}
	result, err := h.store.listObjectVersions(bucket, versionListOptions{
		prefix:          query.Get("prefix"),
		delimiter:       query.Get("delimiter"),
		keyMarker:       query.Get("key-marker"),
		versionIDMarker: versionIDMarker,
		maxKeys:         maxKeys,
	})
	if err != nil {
		log.Printf("list object versions: %v", err)
		writeS3Error(w, errInternal)
		return
	}
	writeXML(w, http.StatusOK, result)
}

// requestedVersionID returns the validated versionId query parameter, or an
// empty string when it is absent.
func requestedVersionID(r *http.Request) (string, error) {
	query := r.URL.Query()
	if !query.Has("versionId") {
		return "", nil
	}
	versionID := query.Get("versionId")
	if !validVersionID(versionID) {
		return "", errInvalidArgument
	}
	return versionID, nil
}

func setVersionHeaders(w http.ResponseWriter, info objectInfo) {
	if info.Versioned {
		w.Header().Set("x-amz-version-id", info.versionName())
	}
	if info.DeleteMarker {
		w.Header().Set("x-amz-delete-marker", "true")
	}
}
