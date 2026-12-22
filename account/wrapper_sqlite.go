package account

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"unicode/utf16"
)

const sqliteHeaderMagic = "SQLite format 3\x00"

type sqliteDB struct {
	mainData   []byte
	pageSize   int
	usableSize int
	encoding   uint32
	pageCount  uint32
	walPages   map[uint32][]byte
}

func openSQLiteReadOnly(path string) (*sqliteDB, error) {
	mainData, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(mainData) < 100 || string(mainData[:16]) != sqliteHeaderMagic {
		return nil, errors.New("sqlite: invalid database header")
	}
	pageSize := int(binary.BigEndian.Uint16(mainData[16:18]))
	if pageSize == 1 {
		pageSize = 65536
	}
	if pageSize < 512 || pageSize > 65536 || pageSize&(pageSize-1) != 0 {
		return nil, fmt.Errorf("sqlite: invalid page size %d", pageSize)
	}
	if len(mainData) < pageSize {
		return nil, errors.New("sqlite: truncated first page")
	}

	pageCount := binary.BigEndian.Uint32(mainData[28:32])
	if pageCount == 0 {
		pageCount = uint32(len(mainData) / pageSize)
	}
	db := &sqliteDB{
		mainData:  mainData,
		pageSize:  pageSize,
		pageCount: pageCount,
	}

	if walData, err := os.ReadFile(path + "-wal"); err == nil {
		if err := db.loadWAL(walData); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	page1, err := db.page(1)
	if err != nil {
		return nil, err
	}
	if len(page1) < 100 || string(page1[:16]) != sqliteHeaderMagic {
		return nil, errors.New("sqlite: invalid effective page 1 header")
	}
	reserved := int(page1[20])
	if reserved >= pageSize-35 {
		return nil, errors.New("sqlite: invalid reserved page space")
	}
	db.usableSize = pageSize - reserved
	db.encoding = binary.BigEndian.Uint32(page1[56:60])
	if db.encoding == 0 {
		db.encoding = 1
	}
	return db, nil
}

func walChecksumBytes(data []byte, s0, s1 uint32, bigEndian bool) (uint32, uint32) {
	for i := 0; i+8 <= len(data); i += 8 {
		var x0, x1 uint32
		if bigEndian {
			x0 = binary.BigEndian.Uint32(data[i : i+4])
			x1 = binary.BigEndian.Uint32(data[i+4 : i+8])
		} else {
			x0 = binary.LittleEndian.Uint32(data[i : i+4])
			x1 = binary.LittleEndian.Uint32(data[i+4 : i+8])
		}
		s0 += x0 + s1
		s1 += x1 + s0
	}
	return s0, s1
}

func (db *sqliteDB) loadWAL(wal []byte) error {
	if len(wal) < 32 {
		return nil
	}
	magic := binary.BigEndian.Uint32(wal[0:4])
	var bigEndian bool
	switch magic {
	case 0x377f0682:
		bigEndian = false
	case 0x377f0683:
		bigEndian = true
	default:
		// Empty or uninitialized WAL header.
		return nil
	}
	if format := binary.BigEndian.Uint32(wal[4:8]); format != 3007000 {
		return fmt.Errorf("sqlite: unsupported wal format %d", format)
	}
	walPageSize := int(binary.BigEndian.Uint32(wal[8:12]))
	if walPageSize != db.pageSize {
		return fmt.Errorf("sqlite: wal page size %d != db page size %d", walPageSize, db.pageSize)
	}
	salt1 := binary.BigEndian.Uint32(wal[16:20])
	salt2 := binary.BigEndian.Uint32(wal[20:24])
	hdrSum1 := binary.BigEndian.Uint32(wal[24:28])
	hdrSum2 := binary.BigEndian.Uint32(wal[28:32])
	s0, s1 := walChecksumBytes(wal[0:24], 0, 0, bigEndian)
	if s0 != hdrSum1 || s1 != hdrSum2 {
		return nil
	}

	frameSize := 24 + db.pageSize
	committed := make(map[uint32][]byte)
	pending := make(map[uint32][]byte)

	for off := 32; off+frameSize <= len(wal); off += frameSize {
		hdr := wal[off : off+24]
		pgNum := binary.BigEndian.Uint32(hdr[0:4])
		dbSize := binary.BigEndian.Uint32(hdr[4:8])
		fSalt1 := binary.BigEndian.Uint32(hdr[8:12])
		fSalt2 := binary.BigEndian.Uint32(hdr[12:16])
		if fSalt1 != salt1 || fSalt2 != salt2 {
			break
		}
		fSum1 := binary.BigEndian.Uint32(hdr[16:20])
		fSum2 := binary.BigEndian.Uint32(hdr[20:24])
		pageData := wal[off+24 : off+frameSize]

		ns0, ns1 := walChecksumBytes(hdr[0:8], s0, s1, bigEndian)
		ns0, ns1 = walChecksumBytes(pageData, ns0, ns1, bigEndian)
		if ns0 != fSum1 || ns1 != fSum2 {
			break
		}
		s0, s1 = ns0, ns1
		if pgNum == 0 {
			break
		}
		pending[pgNum] = pageData
		if dbSize > 0 {
			for p, data := range pending {
				committed[p] = data
			}
			clear(pending)
			db.pageCount = dbSize
			for p := range committed {
				if p > dbSize {
					delete(committed, p)
				}
			}
		}
	}
	if len(committed) > 0 {
		db.walPages = committed
	}
	return nil
}

func (db *sqliteDB) page(pgNum uint32) ([]byte, error) {
	if pgNum == 0 {
		return nil, errors.New("sqlite: invalid page 0")
	}
	if db.walPages != nil {
		if p, ok := db.walPages[pgNum]; ok {
			return p, nil
		}
	}
	off := int64(pgNum-1) * int64(db.pageSize)
	end := off + int64(db.pageSize)
	if off < 0 || end > int64(len(db.mainData)) {
		return nil, fmt.Errorf("sqlite: page %d out of range", pgNum)
	}
	return db.mainData[off:end], nil
}

type sqliteRawRow struct {
	rowid  int64
	values []any
}

func (db *sqliteDB) readTableRows(tableName string) ([]map[string]any, error) {
	rows, _, err := db.readTableRowsWithColumns(tableName)
	return rows, err
}

func (db *sqliteDB) readTableRowsWithColumns(tableName string) ([]map[string]any, []string, error) {
	masterRows, err := db.scanTableBTree(1)
	if err != nil {
		return nil, nil, fmt.Errorf("sqlite: scan sqlite_master: %w", err)
	}
	var rootPage uint32
	var ddl string
	found := false
	for _, r := range masterRows {
		if len(r.values) < 5 {
			continue
		}
		typ, _ := r.values[0].(string)
		name, _ := r.values[1].(string)
		if strings.EqualFold(typ, "table") && strings.EqualFold(name, tableName) {
			rp, ok := sqliteAsInt64(r.values[3])
			if !ok || rp <= 0 || rp > math.MaxUint32 {
				return nil, nil, fmt.Errorf("sqlite: invalid rootpage for table %q", tableName)
			}
			sqlText, _ := r.values[4].(string)
			rootPage = uint32(rp)
			ddl = sqlText
			found = true
			break
		}
	}
	if !found {
		return nil, nil, fmt.Errorf("sqlite: table %q not found", tableName)
	}
	cols, rowidColIdx, err := parseSQLiteCreateTable(ddl)
	if err != nil {
		return nil, nil, fmt.Errorf("sqlite: parse schema for %q: %w", tableName, err)
	}
	rawRows, err := db.scanTableBTree(rootPage)
	if err != nil {
		return nil, nil, fmt.Errorf("sqlite: scan table %q: %w", tableName, err)
	}
	out := make([]map[string]any, 0, len(rawRows))
	for _, r := range rawRows {
		rowMap := make(map[string]any, len(cols))
		for i, col := range cols {
			var val any
			if i < len(r.values) {
				val = r.values[i]
			}
			if i == rowidColIdx && val == nil {
				val = r.rowid
			}
			rowMap[col] = val
		}
		out = append(out, rowMap)
	}
	return out, cols, nil
}

func sqliteHasColumns(cols []string, required ...string) bool {
	for _, req := range required {
		found := false
		for _, col := range cols {
			if strings.EqualFold(col, req) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (db *sqliteDB) scanTableBTree(rootPage uint32) ([]sqliteRawRow, error) {
	visited := make(map[uint32]bool)
	var rows []sqliteRawRow
	if err := db.walkTableBTree(rootPage, 0, visited, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func (db *sqliteDB) walkTableBTree(pgNum uint32, depth int, visited map[uint32]bool, out *[]sqliteRawRow) error {
	if depth > 64 {
		return errors.New("sqlite: btree depth exceeded")
	}
	if visited[pgNum] {
		return fmt.Errorf("sqlite: cycle detected at page %d", pgNum)
	}
	visited[pgNum] = true

	pg, err := db.page(pgNum)
	if err != nil {
		return err
	}
	hdrOff := 0
	if pgNum == 1 {
		hdrOff = 100
	}
	if hdrOff+8 > len(pg) {
		return errors.New("sqlite: truncated btree page header")
	}
	pageType := pg[hdrOff]
	cellCount := int(binary.BigEndian.Uint16(pg[hdrOff+3 : hdrOff+5]))

	switch pageType {
	case 0x05: // table interior
		if hdrOff+12+cellCount*2 > len(pg) {
			return errors.New("sqlite: truncated interior page cell pointers")
		}
		rightMost := binary.BigEndian.Uint32(pg[hdrOff+8 : hdrOff+12])
		ptrBase := hdrOff + 12
		for i := 0; i < cellCount; i++ {
			cellOff := int(binary.BigEndian.Uint16(pg[ptrBase+i*2 : ptrBase+i*2+2]))
			if cellOff+4 > len(pg) {
				return errors.New("sqlite: interior cell out of bounds")
			}
			leftChild := binary.BigEndian.Uint32(pg[cellOff : cellOff+4])
			if err := db.walkTableBTree(leftChild, depth+1, visited, out); err != nil {
				return err
			}
		}
		return db.walkTableBTree(rightMost, depth+1, visited, out)

	case 0x0d: // table leaf
		if hdrOff+8+cellCount*2 > len(pg) {
			return errors.New("sqlite: truncated leaf page cell pointers")
		}
		ptrBase := hdrOff + 8
		for i := 0; i < cellCount; i++ {
			cellOff := int(binary.BigEndian.Uint16(pg[ptrBase+i*2 : ptrBase+i*2+2]))
			if cellOff < hdrOff+8+cellCount*2 || cellOff >= db.usableSize {
				return errors.New("sqlite: leaf cell offset out of bounds")
			}
			row, err := db.readTableLeafCell(pg, cellOff)
			if err != nil {
				return err
			}
			*out = append(*out, row)
		}
		return nil

	default:
		return fmt.Errorf("sqlite: unsupported btree page type 0x%02x", pageType)
	}
}

func (db *sqliteDB) readTableLeafCell(pg []byte, cellOff int) (sqliteRawRow, error) {
	pSizeU, n1, err := readSQLiteVarint(pg[cellOff:])
	if err != nil {
		return sqliteRawRow{}, err
	}
	if pSizeU > 64<<20 {
		return sqliteRawRow{}, errors.New("sqlite: cell payload too large")
	}
	payloadSize := int(pSizeU)
	pos := cellOff + n1

	rowidU, n2, err := readSQLiteVarint(pg[pos:])
	if err != nil {
		return sqliteRawRow{}, err
	}
	pos += n2

	u := db.usableSize
	x := u - 35
	m := ((u - 12) * 32 / 255) - 23
	localSize := payloadSize
	hasOverflow := false
	if payloadSize > x {
		hasOverflow = true
		k := m + ((payloadSize - m) % (u - 4))
		if k <= x {
			localSize = k
		} else {
			localSize = m
		}
	}
	if pos+localSize > u {
		return sqliteRawRow{}, errors.New("sqlite: local cell payload exceeds usable page size")
	}

	var payload []byte
	if !hasOverflow {
		payload = pg[pos : pos+localSize]
	} else {
		if pos+localSize+4 > u {
			return sqliteRawRow{}, errors.New("sqlite: missing overflow page pointer")
		}
		payload = make([]byte, payloadSize)
		copy(payload, pg[pos:pos+localSize])
		written := localSize
		ovfPage := binary.BigEndian.Uint32(pg[pos+localSize : pos+localSize+4])
		seenOvf := make(map[uint32]bool)
		for written < payloadSize {
			if ovfPage == 0 {
				return sqliteRawRow{}, errors.New("sqlite: truncated overflow chain")
			}
			if seenOvf[ovfPage] {
				return sqliteRawRow{}, errors.New("sqlite: cycle in overflow chain")
			}
			seenOvf[ovfPage] = true
			opg, err := db.page(ovfPage)
			if err != nil {
				return sqliteRawRow{}, err
			}
			ovfPage = binary.BigEndian.Uint32(opg[0:4])
			chunk := u - 4
			if rem := payloadSize - written; rem < chunk {
				chunk = rem
			}
			copy(payload[written:written+chunk], opg[4:4+chunk])
			written += chunk
		}
	}

	vals, err := db.decodeRecord(payload)
	if err != nil {
		return sqliteRawRow{}, err
	}
	return sqliteRawRow{
		rowid:  int64(rowidU),
		values: vals,
	}, nil
}

func readSQLiteVarint(b []byte) (uint64, int, error) {
	if len(b) == 0 {
		return 0, 0, errors.New("sqlite: truncated varint")
	}
	var v uint64
	for i := 0; i < 8; i++ {
		if i >= len(b) {
			return 0, 0, errors.New("sqlite: truncated varint")
		}
		c := b[i]
		v = (v << 7) | uint64(c&0x7f)
		if c&0x80 == 0 {
			return v, i + 1, nil
		}
	}
	if len(b) < 9 {
		return 0, 0, errors.New("sqlite: truncated 9-byte varint")
	}
	v = (v << 8) | uint64(b[8])
	return v, 9, nil
}

func (db *sqliteDB) decodeRecord(payload []byte) ([]any, error) {
	hdrSizeU, n, err := readSQLiteVarint(payload)
	if err != nil {
		return nil, err
	}
	if hdrSizeU < uint64(n) || hdrSizeU > uint64(len(payload)) {
		return nil, errors.New("sqlite: invalid record header size")
	}
	hdrSize := int(hdrSizeU)
	var serialTypes []uint64
	pos := n
	for pos < hdrSize {
		st, m, err := readSQLiteVarint(payload[pos:hdrSize])
		if err != nil {
			return nil, err
		}
		serialTypes = append(serialTypes, st)
		pos += m
	}

	bodyPos := hdrSize
	vals := make([]any, len(serialTypes))
	for i, st := range serialTypes {
		switch {
		case st == 0:
			vals[i] = nil
		case st == 1:
			if bodyPos+1 > len(payload) {
				return nil, errors.New("sqlite: truncated int8")
			}
			vals[i] = int64(int8(payload[bodyPos]))
			bodyPos++
		case st == 2:
			if bodyPos+2 > len(payload) {
				return nil, errors.New("sqlite: truncated int16")
			}
			vals[i] = int64(int16(binary.BigEndian.Uint16(payload[bodyPos : bodyPos+2])))
			bodyPos += 2
		case st == 3:
			if bodyPos+3 > len(payload) {
				return nil, errors.New("sqlite: truncated int24")
			}
			v := int32(payload[bodyPos])<<24 | int32(payload[bodyPos+1])<<16 | int32(payload[bodyPos+2])<<8
			vals[i] = int64(v >> 8)
			bodyPos += 3
		case st == 4:
			if bodyPos+4 > len(payload) {
				return nil, errors.New("sqlite: truncated int32")
			}
			vals[i] = int64(int32(binary.BigEndian.Uint32(payload[bodyPos : bodyPos+4])))
			bodyPos += 4
		case st == 5:
			if bodyPos+6 > len(payload) {
				return nil, errors.New("sqlite: truncated int48")
			}
			v := int64(payload[bodyPos])<<56 | int64(payload[bodyPos+1])<<48 |
				int64(payload[bodyPos+2])<<40 | int64(payload[bodyPos+3])<<32 |
				int64(payload[bodyPos+4])<<24 | int64(payload[bodyPos+5])<<16
			vals[i] = v >> 16
			bodyPos += 6
		case st == 6:
			if bodyPos+8 > len(payload) {
				return nil, errors.New("sqlite: truncated int64")
			}
			vals[i] = int64(binary.BigEndian.Uint64(payload[bodyPos : bodyPos+8]))
			bodyPos += 8
		case st == 7:
			if bodyPos+8 > len(payload) {
				return nil, errors.New("sqlite: truncated float64")
			}
			vals[i] = math.Float64frombits(binary.BigEndian.Uint64(payload[bodyPos : bodyPos+8]))
			bodyPos += 8
		case st == 8:
			vals[i] = int64(0)
		case st == 9:
			vals[i] = int64(1)
		case st == 10 || st == 11:
			return nil, fmt.Errorf("sqlite: reserved serial type %d", st)
		case st >= 12 && st%2 == 0:
			sz := int((st - 12) / 2)
			if bodyPos+sz > len(payload) {
				return nil, errors.New("sqlite: truncated blob")
			}
			blob := make([]byte, sz)
			copy(blob, payload[bodyPos:bodyPos+sz])
			vals[i] = blob
			bodyPos += sz
		default:
			sz := int((st - 13) / 2)
			if bodyPos+sz > len(payload) {
				return nil, errors.New("sqlite: truncated text")
			}
			vals[i] = db.decodeText(payload[bodyPos : bodyPos+sz])
			bodyPos += sz
		}
	}
	return vals, nil
}

func (db *sqliteDB) decodeText(raw []byte) string {
	switch db.encoding {
	case 2: // UTF-16le
		n := len(raw) / 2
		u16 := make([]uint16, n)
		for i := 0; i < n; i++ {
			u16[i] = binary.LittleEndian.Uint16(raw[i*2 : i*2+2])
		}
		return string(utf16.Decode(u16))
	case 3: // UTF-16be
		n := len(raw) / 2
		u16 := make([]uint16, n)
		for i := 0; i < n; i++ {
			u16[i] = binary.BigEndian.Uint16(raw[i*2 : i*2+2])
		}
		return string(utf16.Decode(u16))
	default:
		return string(raw)
	}
}

func sqliteAsInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	default:
		return 0, false
	}
}

func sqliteRowField(row map[string]any, name string) (any, bool) {
	if v, ok := row[name]; ok {
		return v, true
	}
	for k, v := range row {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return nil, false
}

// parseSQLiteCreateTable parses a CREATE TABLE statement to extract column names
// in definition order and detect an INTEGER PRIMARY KEY rowid alias column.
func parseSQLiteCreateTable(ddl string) (columns []string, rowidAlias int, err error) {
	rowidAlias = -1
	start := strings.IndexByte(ddl, '(')
	if start < 0 {
		return nil, -1, errors.New("missing column list")
	}
	end := findMatchingParen(ddl, start)
	if end < 0 {
		return nil, -1, errors.New("unclosed column list")
	}
	tail := strings.ToUpper(ddl[end+1:])
	if strings.Contains(tail, "WITHOUT") && strings.Contains(tail, "ROWID") {
		return nil, -1, errors.New("WITHOUT ROWID tables are not supported")
	}

	body := ddl[start+1 : end]
	items := splitSQLTopLevel(body)
	var colTypes []string
	var tablePKCols []string

	for _, rawItem := range items {
		item := strings.TrimSpace(rawItem)
		if item == "" {
			continue
		}
		toks := tokenizeSQLClause(item)
		if len(toks) == 0 {
			continue
		}
		upper0 := strings.ToUpper(toks[0])
		if upper0 == "CONSTRAINT" {
			// Skip CONSTRAINT <name> prefix for table-level constraints.
			if len(toks) >= 3 {
				toks = toks[2:]
				upper0 = strings.ToUpper(toks[0])
			}
		}
		switch upper0 {
		case "PRIMARY":
			// Table-level PRIMARY KEY (col1, ...)
			if len(toks) >= 2 && strings.EqualFold(toks[1], "KEY") {
				if lp := strings.IndexByte(item, '('); lp >= 0 {
					if rp := findMatchingParen(item, lp); rp > lp {
						for _, part := range splitSQLTopLevel(item[lp+1 : rp]) {
							pt := tokenizeSQLClause(part)
							if len(pt) > 0 {
								tablePKCols = append(tablePKCols, unquoteSQLIdent(pt[0]))
							}
						}
					}
				}
			}
			continue
		case "UNIQUE", "CHECK", "FOREIGN":
			continue
		}

		colName := unquoteSQLIdent(toks[0])
		colIdx := len(columns)
		columns = append(columns, colName)

		// Extract declared type tokens (up to the first constraint keyword).
		var typeToks []string
		isInlinePK := false
		isDescPK := false
		for i := 1; i < len(toks); i++ {
			u := strings.ToUpper(toks[i])
			if isSQLColumnConstraintStart(u) {
				// Scan remainder for PRIMARY KEY [DESC]
				for j := i; j < len(toks); j++ {
					if strings.EqualFold(toks[j], "PRIMARY") && j+1 < len(toks) && strings.EqualFold(toks[j+1], "KEY") {
						isInlinePK = true
						if j+2 < len(toks) && strings.EqualFold(toks[j+2], "DESC") {
							isDescPK = true
						}
					}
				}
				break
			}
			typeToks = append(typeToks, u)
		}
		declaredType := strings.Join(typeToks, " ")
		colTypes = append(colTypes, declaredType)
		if isInlinePK && !isDescPK && declaredType == "INTEGER" {
			rowidAlias = colIdx
		}
	}

	if rowidAlias < 0 && len(tablePKCols) == 1 {
		for i, col := range columns {
			if strings.EqualFold(col, tablePKCols[0]) && colTypes[i] == "INTEGER" {
				rowidAlias = i
				break
			}
		}
	}
	if len(columns) == 0 {
		return nil, -1, errors.New("no columns parsed from CREATE TABLE")
	}
	return columns, rowidAlias, nil
}

func isSQLColumnConstraintStart(upperTok string) bool {
	switch upperTok {
	case "CONSTRAINT", "PRIMARY", "NOT", "NULL", "UNIQUE", "CHECK", "DEFAULT", "COLLATE", "REFERENCES", "GENERATED", "AS":
		return true
	default:
		return false
	}
}

func findMatchingParen(s string, openIdx int) int {
	depth := 0
	var quote byte
	for i := openIdx; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if quote == '[' {
				if c == ']' {
					quote = 0
				}
			} else if c == quote {
				if i+1 < len(s) && s[i+1] == quote {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`', '[':
			quote = c
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func splitSQLTopLevel(s string) []string {
	var out []string
	depth := 0
	var quote byte
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if quote == '[' {
				if c == ']' {
					quote = 0
				}
			} else if c == quote {
				if i+1 < len(s) && s[i+1] == quote {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`', '[':
			quote = c
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

func tokenizeSQLClause(s string) []string {
	var toks []string
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
		if i >= len(s) {
			break
		}
		c := s[i]
		if c == '(' {
			end := findMatchingParen(s, i)
			if end < 0 {
				toks = append(toks, s[i:])
				break
			}
			toks = append(toks, s[i:end+1])
			i = end + 1
			continue
		}
		if c == '"' || c == '`' || c == '\'' {
			start := i
			i++
			for i < len(s) {
				if s[i] == c {
					if i+1 < len(s) && s[i+1] == c {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			toks = append(toks, s[start:i])
			continue
		}
		if c == '[' {
			start := i
			i++
			for i < len(s) && s[i] != ']' {
				i++
			}
			if i < len(s) {
				i++
			}
			toks = append(toks, s[start:i])
			continue
		}
		start := i
		for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' && s[i] != '(' && s[i] != ')' {
			i++
		}
		if i == start {
			i++
			continue
		}
		toks = append(toks, s[start:i])
	}
	return toks
}

func unquoteSQLIdent(tok string) string {
	if len(tok) >= 2 {
		switch tok[0] {
		case '"', '`', '\'':
			if tok[len(tok)-1] == tok[0] {
				q := string(tok[0])
				return strings.ReplaceAll(tok[1:len(tok)-1], q+q, q)
			}
		case '[':
			if tok[len(tok)-1] == ']' {
				return tok[1 : len(tok)-1]
			}
		}
	}
	return tok
}
