package lvm

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rpc "github.com/longhorn/types/pkg/generated/imrpc"
)

func TestCreateDevicesFileIfMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), DevicesFileName)

	created, err := createDevicesFileIfMissing(path)
	if err != nil {
		t.Fatalf("failed to initialize devices file: %v", err)
	}
	if !created {
		t.Fatal("expected devices file to be reported as newly created")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("failed to stat devices file: %v", err)
	}
	if info.Size() != 0 {
		t.Fatalf("new devices file size = %v, want 0", info.Size())
	}

	const existingContent = "existing LVM devices file\n"
	if err := os.WriteFile(path, []byte(existingContent), 0600); err != nil {
		t.Fatalf("failed to populate devices file: %v", err)
	}
	created, err = createDevicesFileIfMissing(path)
	if err != nil {
		t.Fatalf("failed to reinitialize devices file: %v", err)
	}
	if created {
		t.Fatal("expected existing devices file to be reused")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read devices file: %v", err)
	}
	if string(content) != existingContent {
		t.Fatalf("devices file was modified: %q", content)
	}
}

func TestCommandArgsDisableUdev(t *testing.T) {
	args := strings.Join(CommandArgs("command-argument"), " ")
	for _, expected := range []string{
		"--devicesfile longhorn.devices",
		`external_device_info_source = "none"`,
		"udev_sync = 0",
		"udev_rules = 0",
		// dmeventd would run its policy commands with the container's
		// lvm.conf, not this configuration.
		"monitoring = 0",
		// Metadata locks must be the host's, or a host-side LVM command
		// racing Longhorn's silently loses updates.
		`locking_dir = "/host/run/lock/lvm"`,
		"command-argument",
	} {
		if !strings.Contains(args, expected) {
			t.Fatalf("LVM arguments %q do not contain %q", args, expected)
		}
	}
}

type fakeExecutor struct {
	outputs         map[string]string
	outputSequences map[string][]string
	errs            map[string]error
	calls           []string
}

func (e *fakeExecutor) Execute(envs []string, binary string, args []string, timeout time.Duration) (string, error) {
	cmd := binary + " " + strings.Join(args, " ")
	e.calls = append(e.calls, cmd)
	bestPrefix := ""
	for prefix := range e.errs {
		if strings.HasPrefix(cmd, prefix) && len(prefix) > len(bestPrefix) {
			bestPrefix = prefix
		}
	}
	if bestPrefix != "" {
		return "", e.errs[bestPrefix]
	}
	bestPrefix = ""
	for prefix := range e.outputSequences {
		if strings.HasPrefix(cmd, prefix) && len(prefix) > len(bestPrefix) {
			bestPrefix = prefix
		}
	}
	if bestPrefix != "" && len(e.outputSequences[bestPrefix]) > 0 {
		output := e.outputSequences[bestPrefix][0]
		e.outputSequences[bestPrefix] = e.outputSequences[bestPrefix][1:]
		return output, nil
	}
	bestPrefix = ""
	for prefix := range e.outputs {
		if strings.HasPrefix(cmd, prefix) && len(prefix) > len(bestPrefix) {
			bestPrefix = prefix
		}
	}
	if bestPrefix != "" {
		return e.outputs[bestPrefix], nil
	}
	if binary == "lvs" {
		return `{"report":[{"lv":[]}]}`, nil
	}
	return "", nil
}

func (e *fakeExecutor) ExecuteWithStdin(binary string, args []string, stdinString string, timeout time.Duration) (string, error) {
	return "", nil
}

func (e *fakeExecutor) ExecuteWithStdinPipe(binary string, args []string, stdinString string, timeout time.Duration) (string, error) {
	return "", nil
}

// testDevices maps the paths the tests use to the device numbers a stat
// would report on the host: two disks, each reachable through an alias, and
// a multipath device.
var testDevices = map[string][2]int64{
	"/dev/sdb":                           {8, 16},
	"/dev/disk/by-id/scsi-3600062b2":     {8, 16},
	"/dev/sdc":                           {8, 32},
	"/dev/disk/by-path/pci-0000:05:00.0": {8, 32},
	"/dev/mapper/mpatha":                 {253, 3},
	"/dev/dm-3":                          {253, 3},
	"dev/sdb-relative":                   {8, 16},
}

func fakeDeviceNumbers(devPath string) (int64, int64, bool, error) {
	numbers, ok := testDevices[devPath]
	if !ok {
		return 0, 0, false, nil
	}
	return numbers[0], numbers[1], true, nil
}

// fakeDeviceHeads holds what reading the start of a device returns in tests;
// devices without an entry read as zeroes.
var fakeDeviceHeads = map[string][]byte{}

// fakeDeviceHeadErrors makes reading the start of a device fail in tests.
var fakeDeviceHeadErrors = map[string]error{}

func fakeReadDeviceHead(devPath string, n int) ([]byte, error) {
	if err, ok := fakeDeviceHeadErrors[devPath]; ok {
		return nil, err
	}
	if head, ok := fakeDeviceHeads[devPath]; ok {
		if len(head) > n {
			head = head[:n]
		}
		return head, nil
	}
	return make([]byte, n), nil
}

func testDisk(executor *fakeExecutor) Disk {
	return Disk{executor: executor, deviceNumbers: fakeDeviceNumbers, readDeviceHead: fakeReadDeviceHead}
}

func slicesContainPrefix(calls []string, prefix string) bool {
	for _, call := range calls {
		if strings.HasPrefix(call, prefix) {
			return true
		}
	}
	return false
}

func lvmCommandPrefix(binary string, args ...string) string {
	return binary + " " + strings.Join(CommandArgs(args...), " ")
}

func lvmPVListAllPrefix() string {
	return lvmCommandPrefix("pvs", "--noheadings", "--separator", ";", "-o", lvmPVFields)
}

func lvmPVListPrefix(vgName string) string {
	return lvmCommandPrefix("pvs", "--noheadings", "--separator", ";", "--select", "vg_name="+vgName, "-o", lvmPVFields)
}

func lvmVGByUUIDPrefix(vgUUID string) string {
	return lvmCommandPrefix("vgs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ";", "--select", "vg_uuid="+vgUUID, "-o", lvmVGFields)
}

func lvmVGListPrefix(vgName string) string {
	return lvmCommandPrefix("vgs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ";", "--select", "vg_name="+vgName, "-o", lvmVGFields)
}

func lvmLVListPrefix(vgName string) string {
	return lvmCommandPrefix("lvs", "--reportformat", "json", "--units", "b", "--nosuffix", "--select", "vg_name="+vgName, "-o", lvmLogicalVolumeFields)
}

func lvmLVReport(vgName, lvName string) string {
	return fmt.Sprintf(`{"report":[{"lv":[{"vg_name":%q,"lv_name":%q,"lv_size":"1073741824","lv_active":"active","lv_path":%q,"lv_tags":"","lv_attr":"-wi-a-----","pool_lv":"","data_percent":""}]}]}`,
		vgName, lvName, "/dev/"+vgName+"/"+lvName)
}

// lvmPVLine renders one pvs report line for a PV on the kernel device path,
// with the device numbers testDevices assigns to it.
func lvmPVLine(path, vgName string) string {
	numbers, ok := testDevices[path]
	if !ok {
		panic("lvmPVLine: unknown test device " + path)
	}
	return fmt.Sprintf("  %s;%s;%d;%d;pvid-%d-%d\n", path, vgName, numbers[0], numbers[1], numbers[0], numbers[1])
}

// lvmVGLine renders one vgs report line: a 100 GiB volume group with half of
// it free, 4 MiB extents and no missing physical volumes.
func lvmVGLine(name, vgUUID string, tags string, lvCount int) string {
	return lvmVGLineMissingPVs(name, vgUUID, tags, lvCount, 0)
}

// lvmVGLineMissingPVs is lvmVGLine with physical volumes the devices file
// does not hold.
func lvmVGLineMissingPVs(name, vgUUID string, tags string, lvCount, missingPVs int) string {
	return fmt.Sprintf("  %s;%s;%s;%d;107374182400;53687091200;4194304;%d\n", name, vgUUID, tags, lvCount, missingPVs)
}

func TestParseDiskPath(t *testing.T) {
	ops := testDisk(&fakeExecutor{})
	for _, tc := range []struct {
		path    string
		devices []string
		wantErr bool
	}{
		{path: "/dev/sdb", devices: []string{"/dev/sdb"}},
		{path: "/dev/sdb;/dev/sdc", devices: []string{"/dev/sdb", "/dev/sdc"}},
		{path: " /dev/sdb ; /dev/disk/by-path/pci-0000:05:00.0 ;", devices: []string{"/dev/sdb", "/dev/disk/by-path/pci-0000:05:00.0"}},
		{path: "data-vg", wantErr: true},
		{path: "/dev/data-vg", wantErr: true},
		{path: "", wantErr: true},
		{path: ";", wantErr: true},
		{path: "/dev/sdb;data-vg", wantErr: true},
		{path: "/dev/", wantErr: true},
		{path: "/mnt/disk", wantErr: true},
		{path: "dev/sdb-relative", wantErr: true},
		{path: "/dev/bad*name", wantErr: true},
		{path: "/dev/-dashed", wantErr: true},
	} {
		dp, err := ops.parseDiskPath(tc.path)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("parseDiskPath(%q) = %+v, want an error", tc.path, dp)
			}
			continue
		}
		if err != nil {
			t.Fatalf("parseDiskPath(%q) failed: %v", tc.path, err)
		}
		if strings.Join(dp.devicePaths(), ";") != strings.Join(tc.devices, ";") {
			t.Fatalf("parseDiskPath(%q) = devices %v, want %v", tc.path, dp.devicePaths(), tc.devices)
		}
	}
}

func TestLVMDiskGet(t *testing.T) {
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix():             lvmPVLine("/dev/sdb", "longhorn-vg-a"),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
	}}
	ops := testDisk(executor)

	diskInfo, err := ops.Get(&rpc.DiskGetRequest{DiskName: "disk-1", DiskPath: "/dev/sdb"})
	if err != nil {
		t.Fatalf("DiskGet failed: %v", err)
	}
	if diskInfo.Uuid != "VG-1" || diskInfo.Id != "VG-1" || diskInfo.Name != "disk-1" || diskInfo.Path != "/dev/sdb" {
		t.Fatalf("unexpected disk identity: %+v", diskInfo)
	}
	if diskInfo.TotalSize != 107374182400 || diskInfo.FreeSize != 53687091200 || diskInfo.BlockSize != 4194304 || diskInfo.TotalBlocks != 25600 {
		t.Fatalf("unexpected disk capacity: %+v", diskInfo)
	}
	if diskInfo.State != lvmDiskStateReady || diskInfo.Type != rpc.DiskType_lvm.String() {
		t.Fatalf("unexpected disk state or type: %+v", diskInfo)
	}
}

func TestLVMDiskGetNotFound(t *testing.T) {
	executor := &fakeExecutor{}
	ops := testDisk(executor)

	_, err := ops.Get(&rpc.DiskGetRequest{DiskName: "disk-1", DiskPath: "/dev/sdb"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("DiskGet error code = %v, want %v: %v", status.Code(err), codes.NotFound, err)
	}
}

func TestLVMDiskGetRefusesForeignVolumeGroup(t *testing.T) {
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix():    lvmPVLine("/dev/sdb", "rhel"),
		lvmVGListPrefix("rhel"): lvmVGLine("rhel", "VG-rhel", "", 3),
	}}
	ops := testDisk(executor)

	_, err := ops.Get(&rpc.DiskGetRequest{DiskName: "disk-1", DiskPath: "/dev/sdb"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("DiskGet error code = %v, want %v: %v", status.Code(err), codes.NotFound, err)
	}
}

func TestLVMDiskCreateFromEmptyDevices(t *testing.T) {
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix(): "",
		// The group vgcreate makes, whatever random name it gets.
		lvmCommandPrefix("vgs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ";", "--select", "vg_name=longhorn-vg-"): lvmVGLine("longhorn-vg-x", "VG-1", VGTag, 0),
	}}
	ops := testDisk(executor)

	diskInfo, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb;/dev/sdc"})
	if err != nil {
		t.Fatalf("DiskCreate failed: %v", err)
	}
	if diskInfo.Uuid != "VG-1" || diskInfo.Path != "/dev/sdb;/dev/sdc" || diskInfo.TotalSize == 0 {
		t.Fatalf("unexpected disk info: %+v", diskInfo)
	}
	for _, expected := range []string{
		lvmCommandPrefix("lvmdevices", "--adddev", "/dev/sdb"),
		lvmCommandPrefix("lvmdevices", "--adddev", "/dev/sdc"),
		"wipefs --noheadings --parsable /dev/sdb",
		"wipefs --noheadings --parsable /dev/sdc",
		lvmCommandPrefix("pvcreate", "/dev/sdb"),
		lvmCommandPrefix("pvcreate", "/dev/sdc"),
		lvmCommandPrefix("vgcreate", "--addtag", VGTag, "--setautoactivation", "n", "longhorn-vg-"),
	} {
		if !slicesContainPrefix(executor.calls, expected) {
			t.Fatalf("expected %q, calls: %v", expected, executor.calls)
		}
	}
	for _, call := range executor.calls {
		if strings.HasPrefix(call, "vgcreate") && !strings.HasSuffix(call, " /dev/sdb /dev/sdc") {
			t.Fatalf("vgcreate must span both devices: %v", call)
		}
	}
	for _, forbidden := range []string{"vgextend", "vgimportdevices", "lvmdevices --deldev", "pvremove"} {
		if slicesContainPrefix(executor.calls, lvmCommandPrefix(forbidden)) || slicesContainPrefix(executor.calls, forbidden) {
			t.Fatalf("%v must not run on a clean creation: %v", forbidden, executor.calls)
		}
	}
}

func TestLVMDiskCreateIsIdempotent(t *testing.T) {
	// Both devices already form one tagged VG, for instance after the node
	// resource was recreated: nothing is labelled or created again, and the
	// LVs of attached engines are brought back.
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix(): lvmPVLine("/dev/sdb", "longhorn-vg-a") +
			lvmPVLine("/dev/sdc", "longhorn-vg-a"),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 1),
	}}
	ops := testDisk(executor)

	diskInfo, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/disk/by-id/scsi-3600062b2;/dev/sdc"})
	if err != nil {
		t.Fatalf("DiskCreate failed: %v", err)
	}
	if diskInfo.Uuid != "VG-1" {
		t.Fatalf("unexpected disk info: %+v", diskInfo)
	}
	for _, forbidden := range []string{"wipefs", "pvcreate", "vgcreate", "vgextend", "vgchange"} {
		if slicesContainPrefix(executor.calls, forbidden) {
			t.Fatalf("%v must not run when the devices already form the disk: %v", forbidden, executor.calls)
		}
	}
	if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvs", "--reportformat", "json")) {
		t.Fatalf("expected the attached logical volumes to be looked up for reactivation: %v", executor.calls)
	}
}

func TestLVMDiskCreateRejectsNonEmptyDevice(t *testing.T) {
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix():                      "",
		"wipefs --noheadings --parsable /dev/sdc": "/dev/sdc;0x438;ext4;;\n",
	}}
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb;/dev/sdc"})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "/dev/sdc") {
		t.Fatalf("DiskCreate error = %v, want InvalidArgument naming /dev/sdc", err)
	}
	if slicesContainPrefix(executor.calls, "pvcreate") || slicesContainPrefix(executor.calls, "vgcreate") {
		t.Fatalf("no device may be labelled when one of them is not empty: %v", executor.calls)
	}
	for _, device := range []string{"/dev/sdb", "/dev/sdc"} {
		if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev", device)) {
			t.Fatalf("expected %v to leave the devices file again: %v", device, executor.calls)
		}
	}
}

func TestLVMDiskCreateRejectsSPDKBlobstoreDevice(t *testing.T) {
	// wipefs knows no SPDK signature, so it reports the device as clean; only
	// the super block magic at the start of the device gives the v2 disk away.
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix():                      "",
		"wipefs --noheadings --parsable /dev/sdb": "",
		"wipefs --noheadings --parsable /dev/sdc": "",
	}}
	fakeDeviceHeads["/dev/sdc"] = []byte("SPDKBLOB")
	t.Cleanup(func() { delete(fakeDeviceHeads, "/dev/sdc") })
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb;/dev/sdc"})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "SPDK blobstore") {
		t.Fatalf("DiskCreate error = %v, want InvalidArgument naming the SPDK blobstore", err)
	}
	if slicesContainPrefix(executor.calls, "pvcreate") || slicesContainPrefix(executor.calls, "vgcreate") {
		t.Fatalf("no device may be labelled when one of them holds a blobstore: %v", executor.calls)
	}
}

func TestLVMDiskCreateRejectsUnreadableDevice(t *testing.T) {
	// A device whose start cannot be read may hold anything, an SPDK
	// blobstore included, so creation must fail instead of labelling it.
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix():                      "",
		"wipefs --noheadings --parsable /dev/sdb": "",
		"wipefs --noheadings --parsable /dev/sdc": "",
	}}
	fakeDeviceHeadErrors["/dev/sdc"] = fmt.Errorf("read /dev/sdc: input/output error")
	t.Cleanup(func() { delete(fakeDeviceHeadErrors, "/dev/sdc") })
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb;/dev/sdc"})
	if err == nil || !strings.Contains(err.Error(), "input/output error") {
		t.Fatalf("DiskCreate error = %v, want the read failure", err)
	}
	if slicesContainPrefix(executor.calls, "pvcreate") || slicesContainPrefix(executor.calls, "vgcreate") {
		t.Fatalf("no device may be labelled when one of them cannot be read: %v", executor.calls)
	}
	for _, device := range []string{"/dev/sdb", "/dev/sdc"} {
		if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev", device)) {
			t.Fatalf("expected %v to leave the devices file again: %v", device, executor.calls)
		}
	}
}

func TestLVMDiskCreateRejectsDeviceInForeignVG(t *testing.T) {
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix():    lvmPVLine("/dev/sdb", "rhel"),
		lvmVGListPrefix("rhel"): lvmVGLine("rhel", "VG-rhel", "", 3),
	}}
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb"})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "rhel") {
		t.Fatalf("DiskCreate error = %v, want FailedPrecondition naming the volume group", err)
	}
	for _, forbidden := range []string{"pvcreate", "vgcreate", "vgchange", "vgextend"} {
		if slicesContainPrefix(executor.calls, forbidden) {
			t.Fatalf("%v must not run on a VG Longhorn does not manage: %v", forbidden, executor.calls)
		}
	}
	if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev", "/dev/sdb")) {
		t.Fatalf("the device of a foreign volume group must leave the devices file again: %v", executor.calls)
	}
}

func TestLVMDiskCreateRejectsAddingDevicesToRegisteredVG(t *testing.T) {
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix():             lvmPVLine("/dev/sdb", "longhorn-vg-a"),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
	}}
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb;/dev/sdc"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("DiskCreate error code = %v, want %v: %v", status.Code(err), codes.FailedPrecondition, err)
	}
	if slicesContainPrefix(executor.calls, "vgextend") || slicesContainPrefix(executor.calls, "pvcreate") {
		t.Fatalf("a registered volume group must not grow: %v", executor.calls)
	}
	if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev", "/dev/sdc")) {
		t.Fatalf("the device that did not join must leave the devices file: %v", executor.calls)
	}
	if slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev", "/dev/sdb")) {
		t.Fatalf("the member of the registered volume group must stay in the devices file: %v", executor.calls)
	}
}

func TestLVMDiskCreateUndoesPartialCreation(t *testing.T) {
	executor := &fakeExecutor{
		outputs: map[string]string{lvmPVListAllPrefix(): ""},
		errs:    map[string]error{lvmCommandPrefix("vgcreate"): fmt.Errorf("vgcreate exploded")},
	}
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb;/dev/sdc"})
	if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "vgcreate exploded") {
		t.Fatalf("unexpected DiskCreate error: %v", err)
	}
	for _, device := range []string{"/dev/sdb", "/dev/sdc"} {
		if !slicesContainPrefix(executor.calls, lvmCommandPrefix("pvremove", "-y", device)) {
			t.Fatalf("expected the physical volume label on %v to be removed again: %v", device, executor.calls)
		}
		if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev", device)) {
			t.Fatalf("expected %v to leave the devices file again: %v", device, executor.calls)
		}
	}
}

func TestLVMDiskCreateReusesOrphanPV(t *testing.T) {
	// A PV left behind by an interrupted creation is not labelled again.
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix(): lvmPVLine("/dev/sdb", ""),
		lvmCommandPrefix("vgs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ";", "--select", "vg_name=longhorn-vg-"): lvmVGLine("longhorn-vg-x", "VG-1", VGTag, 0),
	}}
	ops := testDisk(executor)

	if _, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb"}); err != nil {
		t.Fatalf("DiskCreate failed: %v", err)
	}
	if slicesContainPrefix(executor.calls, "pvcreate") || slicesContainPrefix(executor.calls, "wipefs") {
		t.Fatalf("an existing physical volume must be reused: %v", executor.calls)
	}
	if !slicesContainPrefix(executor.calls, lvmCommandPrefix("vgcreate", "--addtag", VGTag)) {
		t.Fatalf("expected vgcreate: %v", executor.calls)
	}
}

func TestLVMDiskCreateRejectsUnknownPath(t *testing.T) {
	// A disk path lists block devices only; a volume group name is not a
	// valid disk path.
	executor := &fakeExecutor{}
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "data-vg"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("DiskCreate error code = %v, want %v: %v", status.Code(err), codes.InvalidArgument, err)
	}

	_, err = ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb;data-vg"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("DiskCreate error code = %v, want %v for a mixed path: %v", status.Code(err), codes.InvalidArgument, err)
	}
	if len(executor.calls) != 0 {
		t.Fatalf("no LVM command may run for an invalid disk path: %v", executor.calls)
	}
}

func TestLVMDiskDelete(t *testing.T) {
	executor := &fakeExecutor{outputs: map[string]string{
		lvmVGByUUIDPrefix("VG-1"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
		lvmPVListAllPrefix(): lvmPVLine("/dev/sdb", "longhorn-vg-a") +
			lvmPVLine("/dev/sdc", "longhorn-vg-a"),
		lvmPVListPrefix("longhorn-vg-a"): lvmPVLine("/dev/sdb", "longhorn-vg-a") +
			lvmPVLine("/dev/sdc", "longhorn-vg-a"),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
	}}
	ops := testDisk(executor)

	if _, err := ops.Delete(&rpc.DiskDeleteRequest{
		DiskType: rpc.DiskType_lvm, DiskName: "disk-1", DiskUuid: "VG-1", DiskPath: "/dev/disk/by-id/scsi-3600062b2;/dev/sdc",
	}); err != nil {
		t.Fatalf("DiskDelete failed: %v", err)
	}
	for _, expected := range []string{
		lvmCommandPrefix("vgremove", "-y", "longhorn-vg-a"),
		lvmCommandPrefix("pvremove", "-y", "/dev/sdb"),
		lvmCommandPrefix("pvremove", "-y", "/dev/sdc"),
		lvmCommandPrefix("lvmdevices", "--deldev", "/dev/sdb"),
		lvmCommandPrefix("lvmdevices", "--deldev", "/dev/sdc"),
	} {
		if !slicesContainPrefix(executor.calls, expected) {
			t.Fatalf("expected %q, calls: %v", expected, executor.calls)
		}
	}
}

func TestLVMDiskDeleteRefusesUUIDMismatch(t *testing.T) {
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix():             lvmPVLine("/dev/sdb", "longhorn-vg-a"),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
	}}
	ops := testDisk(executor)

	_, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1", DiskUuid: "VG-other", DiskPath: "/dev/disk/by-id/scsi-3600062b2"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("DiskDelete error code = %v, want %v: %v", status.Code(err), codes.FailedPrecondition, err)
	}
	if slicesContainPrefix(executor.calls, "vgremove") || slicesContainPrefix(executor.calls, "pvremove") || slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev")) {
		t.Fatalf("nothing may be removed on a UUID mismatch: %v", executor.calls)
	}
}

func TestLVMDiskDeleteRefusesVolumeGroupWithLVs(t *testing.T) {
	executor := &fakeExecutor{outputs: map[string]string{
		lvmVGByUUIDPrefix("VG-1"):        lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 1),
		lvmPVListAllPrefix():             lvmPVLine("/dev/sdb", "longhorn-vg-a"),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 1),
		lvmLVListPrefix("longhorn-vg-a"): lvmLVReport("longhorn-vg-a", "replica-1"),
	}}
	ops := testDisk(executor)

	_, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1", DiskUuid: "VG-1", DiskPath: "/dev/sdb"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("DiskDelete error code = %v, want %v: %v", status.Code(err), codes.FailedPrecondition, err)
	}
	if slicesContainPrefix(executor.calls, "vgremove") || slicesContainPrefix(executor.calls, "pvremove") {
		t.Fatalf("a volume group with logical volumes must stay: %v", executor.calls)
	}
}

func TestLVMDiskDeleteRefusesForeignVolumeGroup(t *testing.T) {
	executor := &fakeExecutor{outputs: map[string]string{
		lvmVGByUUIDPrefix("VG-rhel"): lvmVGLine("rhel", "VG-rhel", "", 0),
		lvmPVListAllPrefix():         lvmPVLine("/dev/sdb", "rhel"),
		lvmVGListPrefix("rhel"):      lvmVGLine("rhel", "VG-rhel", "", 0),
	}}
	ops := testDisk(executor)

	_, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1", DiskUuid: "VG-rhel", DiskPath: "/dev/sdb"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("DiskDelete error code = %v, want %v: %v", status.Code(err), codes.FailedPrecondition, err)
	}
	if slicesContainPrefix(executor.calls, "vgremove") || slicesContainPrefix(executor.calls, "pvremove") {
		t.Fatalf("a volume group Longhorn does not manage must stay: %v", executor.calls)
	}
}

func TestLVMDiskDeleteWithoutVolumeGroupForgetsDevices(t *testing.T) {
	executor := &fakeExecutor{outputs: map[string]string{lvmPVListAllPrefix(): ""}}
	ops := testDisk(executor)

	if _, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1", DiskPath: "/dev/sdb;/dev/sdc"}); err != nil {
		t.Fatalf("DiskDelete failed: %v", err)
	}
	for _, device := range []string{"/dev/sdb", "/dev/sdc"} {
		if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev", device)) {
			t.Fatalf("expected %v to leave the devices file: %v", device, executor.calls)
		}
	}
	if slicesContainPrefix(executor.calls, "vgremove") || slicesContainPrefix(executor.calls, "pvremove") {
		t.Fatalf("nothing else may run without a volume group: %v", executor.calls)
	}
}

func TestLVMDiskGetRejectsPartialDiskPath(t *testing.T) {
	// /dev/sdb is one of the two devices of longhorn-vg-a. A subset path must
	// not resolve to the volume group, or Get would report another disk; the
	// same check catches a volume group that was modified on the host.
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix(): lvmPVLine("/dev/sdb", "longhorn-vg-a") +
			lvmPVLine("/dev/sdc", "longhorn-vg-a"),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
	}}
	ops := testDisk(executor)

	_, err := ops.Get(&rpc.DiskGetRequest{DiskName: "disk-1", DiskPath: "/dev/sdb"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("DiskGet error code = %v, want %v: %v", status.Code(err), codes.FailedPrecondition, err)
	}
}

func TestLVMDiskDeleteRefusesPartialDiskPath(t *testing.T) {
	// Deleting by a path that only partly overlaps another disk's volume
	// group must not tear that volume group down or touch its devices-file
	// entries.
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix(): lvmPVLine("/dev/sdb", "longhorn-vg-a") +
			lvmPVLine("/dev/sdc", "longhorn-vg-a"),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
	}}
	ops := testDisk(executor)

	_, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1", DiskPath: "/dev/sdb"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("DiskDelete error code = %v, want %v: %v", status.Code(err), codes.NotFound, err)
	}
	if slicesContainPrefix(executor.calls, "vgremove") || slicesContainPrefix(executor.calls, "pvremove") || slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev")) {
		t.Fatalf("nothing may be removed for a partial disk path: %v", executor.calls)
	}
}

func TestLVMDiskCreateRejectsPartialDiskPath(t *testing.T) {
	// The registered volume group spans /dev/sdb and /dev/sdc; registering
	// /dev/sdb alone must not return it as if it were the requested disk.
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix(): lvmPVLine("/dev/sdb", "longhorn-vg-a") +
			lvmPVLine("/dev/sdc", "longhorn-vg-a"),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
	}}
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb"})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "spans more devices") {
		t.Fatalf("DiskCreate error = %v, want FailedPrecondition about the volume group spanning more devices", err)
	}
	if slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev", "/dev/sdb")) {
		t.Fatalf("the member of the volume group must stay in the devices file: %v", executor.calls)
	}
}

func TestLVMDiskDeleteCleansVanishedDevices(t *testing.T) {
	// One device of the disk is gone; the deletion must still remove both
	// devices-file entries instead of failing the path parse forever.
	executor := &fakeExecutor{outputs: map[string]string{lvmPVListAllPrefix(): ""}}
	ops := testDisk(executor)

	if _, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1", DiskPath: "/dev/sdb;/dev/vanished"}); err != nil {
		t.Fatalf("DiskDelete failed: %v", err)
	}
	for _, device := range []string{"/dev/sdb", "/dev/vanished"} {
		if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev", device)) {
			t.Fatalf("expected %v to leave the devices file: %v", device, executor.calls)
		}
	}
}

func TestLVMDiskDeleteVanishedSingleDevice(t *testing.T) {
	// A vanished /dev/sdX fails the strict parse, which requires a block
	// device: deletion keeps it as a device path so its devices-file entry
	// still leaves the devices file.
	executor := &fakeExecutor{outputs: map[string]string{lvmPVListAllPrefix(): ""}}
	ops := testDisk(executor)

	if _, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1", DiskPath: "/dev/vanished"}); err != nil {
		t.Fatalf("DiskDelete failed: %v", err)
	}
	if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev", "/dev/vanished")) {
		t.Fatalf("expected the vanished device to leave the devices file: %v", executor.calls)
	}
}

func TestLVMDiskDeleteSkipsMissingPhysicalVolume(t *testing.T) {
	// vgremove -y succeeds although one physical volume's device is missing
	// (vgremove handles missing PVs and -y skips the removal check). The
	// missing volume cannot be pvremoved, and its devices-file entry can
	// only go by PVID. pvs reports the missing PV with device numbers 0;0,
	// as observed on lvm2 2.03.16.
	executor := &fakeExecutor{outputs: map[string]string{
		lvmVGByUUIDPrefix("VG-1"):        lvmVGLineMissingPVs("longhorn-vg-a", "VG-1", VGTag, 0, 1),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLineMissingPVs("longhorn-vg-a", "VG-1", VGTag, 0, 1),
		lvmPVListPrefix("longhorn-vg-a"): lvmPVLine("/dev/sdb", "longhorn-vg-a") +
			"  [unknown];longhorn-vg-a;0;0;Mi55in-gPVu-id00\n",
	}}
	ops := testDisk(executor)

	if _, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1", DiskUuid: "VG-1"}); err != nil {
		t.Fatalf("DiskDelete failed: %v", err)
	}
	for _, expected := range []string{
		lvmCommandPrefix("vgremove", "-y", "longhorn-vg-a"),
		lvmCommandPrefix("pvremove", "-y", "/dev/sdb"),
		lvmCommandPrefix("lvmdevices", "--deldev", "/dev/sdb"),
		lvmCommandPrefix("lvmdevices", "--delpvid", "Mi55in-gPVu-id00"),
	} {
		if !slicesContainPrefix(executor.calls, expected) {
			t.Fatalf("expected %q, calls: %v", expected, executor.calls)
		}
	}
	if slicesContainPrefix(executor.calls, lvmCommandPrefix("pvremove", "-y", "[unknown]")) {
		t.Fatalf("pvremove must not run on a missing physical volume: %v", executor.calls)
	}
}

func TestLVMDiskDeleteRetryRemovesOrphanPhysicalVolumes(t *testing.T) {
	// An earlier deletion removed the volume group but failed in the loop
	// after vgremove, leaving physical volume labels with no group on the
	// devices. The retry resolves no volume group and must still strip the
	// labels off the path's devices before dropping their devices-file
	// entries.
	executor := &fakeExecutor{outputs: map[string]string{
		lvmVGByUUIDPrefix("VG-1"): "",
		lvmPVListAllPrefix():      lvmPVLine("/dev/sdb", "") + lvmPVLine("/dev/sdc", ""),
	}}
	ops := testDisk(executor)

	if _, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1", DiskPath: "/dev/sdb;/dev/sdc", DiskUuid: "VG-1"}); err != nil {
		t.Fatalf("DiskDelete failed: %v", err)
	}
	for _, expected := range []string{
		lvmCommandPrefix("pvremove", "-y", "/dev/sdb"),
		lvmCommandPrefix("pvremove", "-y", "/dev/sdc"),
		lvmCommandPrefix("lvmdevices", "--deldev", "/dev/sdb"),
		lvmCommandPrefix("lvmdevices", "--deldev", "/dev/sdc"),
	} {
		if !slicesContainPrefix(executor.calls, expected) {
			t.Fatalf("expected %q, calls: %v", expected, executor.calls)
		}
	}
	if slicesContainPrefix(executor.calls, "vgremove") {
		t.Fatalf("no volume group exists to remove: %v", executor.calls)
	}
}

func TestLVMDiskCreateUndoesRegistrationWhenModeSettlementFails(t *testing.T) {
	// The volume group was created, but creating the thin pool failed: the
	// group, the physical volume and the devices-file entry must be undone
	// so the next registration starts clean.
	executor := &fakeExecutor{
		outputs: map[string]string{
			lvmPVListAllPrefix(): "",
			lvmCommandPrefix("vgs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ";", "--select", "vg_name=longhorn-vg-"): lvmVGLine("longhorn-vg-x", "VG-1", VGTag, 0),
		},
		errs: map[string]error{lvmCommandPrefix("lvcreate", "-y", "--type", "thin-pool"): fmt.Errorf("no space for the pool")},
	}
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb", ProvisioningMode: ProvisioningModeThin})
	if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "no space for the pool") {
		t.Fatalf("unexpected DiskCreate error: %v", err)
	}
	for _, expected := range []string{
		lvmCommandPrefix("vgremove", "-y", "longhorn-vg-"),
		lvmCommandPrefix("pvremove", "-y", "/dev/sdb"),
		lvmCommandPrefix("lvmdevices", "--deldev", "/dev/sdb"),
	} {
		if !slicesContainPrefix(executor.calls, expected) {
			t.Fatalf("expected %q, calls: %v", expected, executor.calls)
		}
	}
}

func TestEnsureThinPoolRefreshesVolumeGroupAfterRemovingInvalidPool(t *testing.T) {
	// The invalid empty pool is removed and recreated. Without re-reading the
	// volume group, vg.Free would not include the extents lvremove released
	// and the new pool would be undersized or fail the reserve check.
	invalidPool := fmt.Sprintf(`{"report":[{"lv":[{"vg_name":"longhorn-vg-a","lv_name":%q,"lv_size":"48318382080","lv_active":"active","lv_path":"","lv_tags":"","lv_attr":"twi-a-t---","pool_lv":"","data_percent":"0.00"}]}]}`, ThinPoolName)
	validPool := fmt.Sprintf(`{"report":[{"lv":[{"vg_name":"longhorn-vg-a","lv_name":%q,"lv_size":"48318382080","lv_active":"active","lv_path":"","lv_tags":"","lv_attr":"twi-a-tz--","pool_lv":"","data_percent":"0.00"}]}]}`, ThinPoolName)
	poolQuery := lvmCommandPrefix("lvs", "--reportformat", "json", "--units", "b", "--nosuffix", "--select", "vg_name=longhorn-vg-a && lv_name="+ThinPoolName, "-o", lvmLogicalVolumeFields)
	executor := &fakeExecutor{
		outputs: map[string]string{
			lvmLVListPrefix("longhorn-vg-a"): invalidPool,
			lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
			poolQuery:                        validPool,
		},
		// Absent right after the removal, present again after the creation.
		outputSequences: map[string][]string{poolQuery: {`{"report":[{"lv":[]}]}`}},
	}
	// Stale: the group looks too full to hold a pool until it is re-read.
	vg := &lvmVG{Name: "longhorn-vg-a", UUID: "VG-1", Size: 107374182400, Free: 1048576, ExtentSize: 4194304}
	pool := &LogicalVolume{VGName: "longhorn-vg-a", Name: ThinPoolName, Size: 48318382080, Active: true, Attr: "twi-a-t---"}

	got, err := ensureThinPool(executor, vg, pool)
	if err != nil {
		t.Fatalf("ensureThinPool failed: %v", err)
	}
	if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvremove", "-y", "longhorn-vg-a/"+ThinPoolName)) {
		t.Fatalf("the invalid empty pool must be removed: %v", executor.calls)
	}
	if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvcreate", "-y", "--type", "thin-pool", "-n", ThinPoolName, "-L", "48318382080b")) {
		t.Fatalf("the pool must be recreated from the refreshed free capacity: %v", executor.calls)
	}
	if got == nil || got.Attr != "twi-a-tz--" {
		t.Fatalf("ensureThinPool must return the recreated pool: %+v", got)
	}
}

func TestLVMDiskCreatePropagatesPVInspectionFailure(t *testing.T) {
	executor := &fakeExecutor{errs: map[string]error{
		lvmPVListAllPrefix(): fmt.Errorf("devices file is unavailable"),
	}}
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb"})
	if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "devices file is unavailable") {
		t.Fatalf("unexpected DiskCreate error: %v", err)
	}
	if slicesContainPrefix(executor.calls, "pvcreate") {
		t.Fatalf("pvcreate must not run when the PV inspection fails: %v", executor.calls)
	}
}

func TestVGNameForDiskUUID(t *testing.T) {
	executor := &fakeExecutor{outputs: map[string]string{
		lvmVGByUUIDPrefix("VG-1"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
	}}
	name, err := VGNameForDiskUUID(executor, "VG-1")
	if err != nil || name != "longhorn-vg-a" {
		t.Fatalf("VGNameForDiskUUID = %q, %v; want longhorn-vg-a", name, err)
	}
	if _, err := VGNameForDiskUUID(executor, "VG-missing"); err == nil {
		t.Fatal("an unknown volume group UUID must be an error")
	}

}

func TestLookupDeviceNumbers(t *testing.T) {
	if _, _, found, err := lookupDeviceNumbers(filepath.Join(t.TempDir(), "missing")); err != nil || found {
		t.Fatalf("missing path: found=%v err=%v, want not found without error", found, err)
	}
	// A directory must come back as not found rather than as an error: an
	// active volume group's /dev/<vg> is a directory of LV links, which
	// parseDiskPath reports as not being a block device.
	if _, _, found, err := lookupDeviceNumbers(t.TempDir()); err != nil || found {
		t.Fatalf("directory: found=%v err=%v, want not found without error", found, err)
	}
	regular := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(regular, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, found, err := lookupDeviceNumbers(regular); err != nil || found {
		t.Fatalf("regular file: found=%v err=%v, want not found without error", found, err)
	}
}

func TestLVMDiskDeleteWithoutPathOrUUIDIsNoop(t *testing.T) {
	// A disk that never became ready is deleted by the manager with the
	// empty path and UUID of its status.
	executor := &fakeExecutor{}
	ops := testDisk(executor)

	if _, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1"}); err != nil {
		t.Fatalf("DiskDelete failed: %v", err)
	}
	if len(executor.calls) != 0 {
		t.Fatalf("no LVM command may run without a path or UUID: %v", executor.calls)
	}
}

func TestLVMDiskDeleteByUUIDOnly(t *testing.T) {
	executor := &fakeExecutor{outputs: map[string]string{
		lvmVGByUUIDPrefix("VG-1"):        lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
		lvmPVListPrefix("longhorn-vg-a"): lvmPVLine("/dev/sdb", "longhorn-vg-a"),
	}}
	ops := testDisk(executor)

	if _, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1", DiskUuid: "VG-1"}); err != nil {
		t.Fatalf("DiskDelete failed: %v", err)
	}
	for _, expected := range []string{
		lvmCommandPrefix("vgremove", "-y", "longhorn-vg-a"),
		lvmCommandPrefix("pvremove", "-y", "/dev/sdb"),
		lvmCommandPrefix("lvmdevices", "--deldev", "/dev/sdb"),
	} {
		if !slicesContainPrefix(executor.calls, expected) {
			t.Fatalf("expected %q, calls: %v", expected, executor.calls)
		}
	}
}

func TestLVMDiskDeleteByUUIDIsIdempotent(t *testing.T) {
	// The volume group is already gone; deleting the disk again must succeed
	// without touching anything.
	executor := &fakeExecutor{}
	ops := testDisk(executor)

	if _, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1", DiskUuid: "VG-gone"}); err != nil {
		t.Fatalf("DiskDelete failed: %v", err)
	}
	if slicesContainPrefix(executor.calls, "vgremove") || slicesContainPrefix(executor.calls, "pvremove") || slicesContainPrefix(executor.calls, "lvmdevices") {
		t.Fatalf("nothing may be removed when the volume group is gone: %v", executor.calls)
	}
}

func TestLVMDiskDeleteIgnoresVanishedDevicePath(t *testing.T) {
	// The devices the disk was registered with are gone, but the volume
	// group still exists on others and the UUID finds it.
	executor := &fakeExecutor{outputs: map[string]string{
		lvmVGByUUIDPrefix("VG-1"):        lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 0),
		lvmPVListPrefix("longhorn-vg-a"): lvmPVLine("/dev/sdc", "longhorn-vg-a"),
	}}
	ops := testDisk(executor)

	if _, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1", DiskUuid: "VG-1", DiskPath: "/dev/disk/by-id/gone"}); err != nil {
		t.Fatalf("DiskDelete failed: %v", err)
	}
	if !slicesContainPrefix(executor.calls, lvmCommandPrefix("vgremove", "-y", "longhorn-vg-a")) {
		t.Fatalf("the volume group found by UUID must be removed: %v", executor.calls)
	}
}

func TestLVMDiskDeleteRemovesEmptyThinPool(t *testing.T) {
	pool := fmt.Sprintf(`{"report":[{"lv":[{"vg_name":"longhorn-vg-a","lv_name":%q,"lv_size":"53687091200","lv_active":"active","lv_path":"","lv_tags":"","lv_attr":"twi-a-tz--","pool_lv":"","data_percent":"0.00"}]}]}`, ThinPoolName)
	executor := &fakeExecutor{outputs: map[string]string{
		lvmVGByUUIDPrefix("VG-1"):        lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 1),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 1),
		lvmPVListPrefix("longhorn-vg-a"): lvmPVLine("/dev/sdb", "longhorn-vg-a"),
		lvmLVListPrefix("longhorn-vg-a"): pool,
	}}
	ops := testDisk(executor)

	if _, err := ops.Delete(&rpc.DiskDeleteRequest{DiskName: "disk-1", DiskUuid: "VG-1", DiskPath: "/dev/sdb"}); err != nil {
		t.Fatalf("DiskDelete failed: %v", err)
	}
	for _, expected := range []string{
		lvmCommandPrefix("lvremove", "-y", "longhorn-vg-a/"+ThinPoolName),
		lvmCommandPrefix("vgremove", "-y", "longhorn-vg-a"),
	} {
		if !slicesContainPrefix(executor.calls, expected) {
			t.Fatalf("expected %q, calls: %v", expected, executor.calls)
		}
	}
}

func TestLVMDiskGetActivatesInactiveThinPool(t *testing.T) {
	// After a node reboot the pool is inactive (autoactivation is off for the
	// whole volume group) and lvs reports no usage for it. The refresh must
	// activate the pool and report capacity from the refreshed usage, not
	// treat the missing usage as an empty pool.
	poolQuery := lvmCommandPrefix("lvs", "--reportformat", "json", "--units", "b", "--nosuffix", "--select", "vg_name=longhorn-vg-a && lv_name="+ThinPoolName, "-o", lvmLogicalVolumeFields)
	inactivePool := fmt.Sprintf(`{"report":[{"lv":[{"vg_name":"longhorn-vg-a","lv_name":%q,"lv_size":"10737418240","lv_active":"","lv_path":"","lv_tags":"","lv_attr":"twi---tz--","pool_lv":"","data_percent":""}]}]}`, ThinPoolName)
	activePool := fmt.Sprintf(`{"report":[{"lv":[{"vg_name":"longhorn-vg-a","lv_name":%q,"lv_size":"10737418240","lv_active":"active","lv_path":"","lv_tags":"","lv_attr":"twi-a-tz--","pool_lv":"","data_percent":"50.00"}]}]}`, ThinPoolName)
	executor := &fakeExecutor{
		outputs: map[string]string{
			lvmPVListAllPrefix():             lvmPVLine("/dev/sdb", "longhorn-vg-a"),
			lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 1),
			poolQuery:                        activePool,
		},
		outputSequences: map[string][]string{poolQuery: {inactivePool}},
	}
	ops := testDisk(executor)

	diskInfo, err := ops.Get(&rpc.DiskGetRequest{DiskName: "disk-1", DiskPath: "/dev/sdb"})
	if err != nil {
		t.Fatalf("DiskGet failed: %v", err)
	}
	if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvchange", "-ay", "longhorn-vg-a/"+ThinPoolName)) {
		t.Fatalf("an inactive thin pool must be activated before reading its usage: %v", executor.calls)
	}
	if diskInfo.TotalSize != 10737418240 || diskInfo.FreeSize != 5368709120 {
		t.Fatalf("capacity must come from the refreshed pool usage: %+v", diskInfo)
	}
}

func TestEnsureThinPoolActivatesInactivePool(t *testing.T) {
	poolQuery := lvmCommandPrefix("lvs", "--reportformat", "json", "--units", "b", "--nosuffix", "--select", "vg_name=longhorn-vg-a && lv_name="+ThinPoolName, "-o", lvmLogicalVolumeFields)
	activePool := fmt.Sprintf(`{"report":[{"lv":[{"vg_name":"longhorn-vg-a","lv_name":%q,"lv_size":"10737418240","lv_active":"active","lv_path":"","lv_tags":"","lv_attr":"twi-a-tz--","pool_lv":"","data_percent":"50.00"}]}]}`, ThinPoolName)
	executor := &fakeExecutor{outputs: map[string]string{poolQuery: activePool}}
	vg := &lvmVG{Name: "longhorn-vg-a", UUID: "VG-1", Size: 107374182400, Free: ThinPoolReserveBytes, ExtentSize: 4194304}
	pool := &LogicalVolume{VGName: "longhorn-vg-a", Name: ThinPoolName, Size: 10737418240, Active: false, Attr: "twi---tz--"}

	got, err := ensureThinPool(executor, vg, pool)
	if err != nil {
		t.Fatalf("ensureThinPool failed: %v", err)
	}
	if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvchange", "-ay", "longhorn-vg-a/"+ThinPoolName)) {
		t.Fatalf("an inactive thin pool must be activated: %v", executor.calls)
	}
	if !got.Active || got.DataUsagePercentage != 50 {
		t.Fatalf("ensureThinPool must return the refreshed pool: %+v", got)
	}
}

func TestLVMDiskCreateRejectsUntaggedVolumeGroup(t *testing.T) {
	// vgcreate adds the tag atomically, so an untagged volume group is not
	// Longhorn's whatever its name; taking it over would present its
	// logical volumes as replicas.
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix():             lvmPVLine("/dev/sdb", "longhorn-vg-a"),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", "", 0),
	}}
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("an untagged volume group must be rejected, got: %v", err)
	}
	if slicesContainPrefix(executor.calls, "vgchange") {
		t.Fatalf("an untagged volume group must not be tagged: %v", executor.calls)
	}
	if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev", "/dev/sdb")) {
		t.Fatalf("the rejected devices must leave the devices file: %v", executor.calls)
	}
}

func TestLVMDiskCreateThinCreatesPool(t *testing.T) {
	lvsVGPrefix := lvmCommandPrefix("lvs", "--reportformat", "json", "--units", "b", "--nosuffix", "--select", "vg_name=longhorn-vg-")
	poolReport := fmt.Sprintf(`{"report":[{"lv":[{"vg_name":"longhorn-vg-x","lv_name":%q,"lv_size":"48318382080","lv_active":"active","lv_path":"","lv_tags":"","lv_attr":"twi-a-tz--","pool_lv":"","data_percent":"0.00"}]}]}`, ThinPoolName)
	executor := &fakeExecutor{
		outputs: map[string]string{
			lvmPVListAllPrefix(): "",
			lvmCommandPrefix("vgs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ";", "--select", "vg_name=longhorn-vg-"): lvmVGLine("longhorn-vg-x", "VG-1", VGTag, 0),
			lvsVGPrefix: poolReport,
		},
		// The mode check runs before the pool exists; after lvcreate the
		// pool is visible.
		outputSequences: map[string][]string{
			lvsVGPrefix: {`{"report":[{"lv":[]}]}`},
		},
	}
	ops := testDisk(executor)

	diskInfo, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb", ProvisioningMode: ProvisioningModeThin})
	if err != nil {
		t.Fatalf("DiskCreate failed: %v", err)
	}
	if !slicesContainPrefix(executor.calls, lvmCommandPrefix("lvcreate", "-y", "--type", "thin-pool", "-n", ThinPoolName, "-L", "48318382080b", "--zero", "y", "longhorn-vg-")) {
		t.Fatalf("registering a thin disk must create the thin pool: %v", executor.calls)
	}
	if diskInfo.Uuid != "VG-1" {
		t.Fatalf("unexpected disk info: %+v", diskInfo)
	}
}

func TestLVMDiskCreateThickRejectsVolumeGroupWithPool(t *testing.T) {
	pool := fmt.Sprintf(`{"report":[{"lv":[{"vg_name":"longhorn-vg-a","lv_name":%q,"lv_size":"48318382080","lv_active":"active","lv_path":"","lv_tags":"","lv_attr":"twi-a-tz--","pool_lv":"","data_percent":"0.00"}]}]}`, ThinPoolName)
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix():             lvmPVLine("/dev/sdb", "longhorn-vg-a"),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 1),
		lvmCommandPrefix("lvs", "--reportformat", "json", "--units", "b", "--nosuffix", "--select", "vg_name=longhorn-vg-a"): pool,
	}}
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb", ProvisioningMode: ProvisioningModeThick})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "thick disk") {
		t.Fatalf("expected a thick registration of a thin volume group to be rejected, got %v", err)
	}
}

func TestLVMDiskCreateThinRejectsVolumeGroupWithThickLVs(t *testing.T) {
	thick := `{"report":[{"lv":[{"vg_name":"longhorn-vg-a","lv_name":"vol-1-r-abc","lv_size":"1073741824","lv_active":"active","lv_path":"/dev/longhorn-vg-a/vol-1-r-abc","lv_tags":"","lv_attr":"-wi-a-----","pool_lv":"","data_percent":""}]}]}`
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix():             lvmPVLine("/dev/sdb", "longhorn-vg-a"),
		lvmVGListPrefix("longhorn-vg-a"): lvmVGLine("longhorn-vg-a", "VG-1", VGTag, 1),
		lvmCommandPrefix("lvs", "--reportformat", "json", "--units", "b", "--nosuffix", "--select", "vg_name=longhorn-vg-a"): thick,
	}}
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb", ProvisioningMode: ProvisioningModeThin})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "thin disk") {
		t.Fatalf("expected a thin registration of a thick volume group to be rejected, got %v", err)
	}
}

func TestLVMDiskCreateRejectsInvalidProvisioningMode(t *testing.T) {
	ops := testDisk(&fakeExecutor{})
	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb", ProvisioningMode: "sparse"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected an invalid provisioning mode to be rejected, got %v", err)
	}
}

func TestLVMDiskCreateRollbackKeepsListedDevices(t *testing.T) {
	// /dev/sdb and /dev/sdc each already back a registered volume group, so
	// the path mixes two disks and registration fails after both devices were
	// (re-)added to the devices file. lvmdevices --adddev succeeds for a
	// device that is already listed, so the rollback must not drop either
	// entry: the volume groups they back are in use.
	executor := &fakeExecutor{outputs: map[string]string{
		lvmPVListAllPrefix(): lvmPVLine("/dev/sdb", "longhorn-vg-a") +
			lvmPVLine("/dev/sdc", "longhorn-vg-b"),
	}}
	ops := testDisk(executor)

	_, err := ops.Create(&rpc.DiskCreateRequest{DiskName: "disk-1", DiskPath: "/dev/sdb;/dev/sdc"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected a path mixing two volume groups to be rejected, got %v", err)
	}
	if slicesContainPrefix(executor.calls, lvmCommandPrefix("lvmdevices", "--deldev")) {
		t.Fatalf("the rollback must keep devices the devices file already held: %v", executor.calls)
	}
}
