package agent

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// MariaDB's mysqldump wrote a trigger made as CREATE TRIGGER `src`.t ... ON
// `src`.items with the database in it, so restoring into a new database
// created the trigger back in src and failed with ERROR 1359.
func TestUnqualifyTriggers(t *testing.T) {
	const head = "/*!50003 CREATE*/ /*!50017 DEFINER=`root`@`localhost`*/ /*!50003 TRIGGER "
	cases := []struct{ name, in, want string }{
		{"quoted", head + "`src`.up BEFORE INSERT ON `src`.t FOR EACH ROW SET NEW.a=UPPER(NEW.a) */;;\n",
			head + "up BEFORE INSERT ON t FOR EACH ROW SET NEW.a=UPPER(NEW.a) */;;\n"},
		{"bare", head + "src.`up` AFTER DELETE ON src.`t` FOR EACH ROW SET @x = src.f() */;;\n",
			head + "`up` AFTER DELETE ON `t` FOR EACH ROW SET @x = src.f() */;;\n"},
		{"already bare", head + "`up` BEFORE INSERT ON `t` FOR EACH ROW SET NEW.a=1 */;;\n",
			head + "`up` BEFORE INSERT ON `t` FOR EACH ROW SET NEW.a=1 */;;\n"},
		{"backtick in a name", head + "`s``rc`.`u.p` BEFORE UPDATE ON `s``rc`.`t t` FOR EACH ROW SET NEW.a=1 */;;\n",
			head + "`u.p` BEFORE UPDATE ON `t t` FOR EACH ROW SET NEW.a=1 */;;\n"},
		{"not a trigger", "INSERT INTO `t` VALUES ('/*!50003 TRIGGER `src`.up ON `src`.t');\n",
			"INSERT INTO `t` VALUES ('/*!50003 TRIGGER `src`.up ON `src`.t');\n"},
		{"no last newline", "-- Dump completed", "-- Dump completed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := "SET NAMES utf8mb4;\n" + c.in
			got, err := io.ReadAll(iotest.OneByteReader(unqualifyTriggers(strings.NewReader(in))))
			if err != nil {
				t.Fatal(err)
			}
			if want := "SET NAMES utf8mb4;\n" + c.want; string(got) != want {
				t.Fatalf("got\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// A line longer than the reader's buffer passes through whole, and what
// follows it is still looked at.
func TestUnqualifyTriggersLongLine(t *testing.T) {
	long := "INSERT INTO t VALUES ('" + strings.Repeat("x", 3<<20) + "');\n"
	trig := "/*!50003 CREATE*/ /*!50003 TRIGGER `src`.up BEFORE INSERT ON `src`.t FOR EACH ROW SET NEW.a=1 */;;\n"
	got, err := io.ReadAll(unqualifyTriggers(strings.NewReader(long + trig)))
	if err != nil {
		t.Fatal(err)
	}
	want := long + "/*!50003 CREATE*/ /*!50003 TRIGGER up BEFORE INSERT ON t FOR EACH ROW SET NEW.a=1 */;;\n"
	if !bytes.Equal(got, []byte(want)) {
		t.Fatalf("long line mangled: %d bytes, want %d", len(got), len(want))
	}
}
