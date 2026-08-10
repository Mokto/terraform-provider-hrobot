package provider

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/mokto/terraform-provider-hrobot/internal/client"
	sshx "github.com/mokto/terraform-provider-hrobot/internal/ssh"
)

// buildAutosetupContent generates autosetup configuration from parameters
func buildAutosetupContent(serverName, arch, cryptPassword, filesystemType string, raidLevel int64, drive1, drive2 string, noUEFI bool) string {
	// Build the autosetup content
	var content string

	// If drive2 is empty, we're using single disk setup (no RAID)
	if drive2 == "" {
		if noUEFI {
			content = fmt.Sprintf(`CRYPTPASSWORD %s
DRIVE1 %s
BOOTLOADER grub
PART /boot ext4 1G
PART /     %s all crypt
IMAGE /root/images/Ubuntu-2404-noble-%s-base.tar.zst
SSHKEYS_URL /root/.ssh/authorized_keys
HOSTNAME %s`, cryptPassword, drive1, filesystemType, arch, serverName)
		} else {
			content = fmt.Sprintf(`CRYPTPASSWORD %s
DRIVE1 %s
BOOTLOADER grub
PART /boot/efi esp 512M
PART /boot ext4 1G
PART /     %s all crypt
IMAGE /root/images/Ubuntu-2404-noble-%s-base.tar.zst
SSHKEYS_URL /root/.ssh/authorized_keys
HOSTNAME %s`, cryptPassword, drive1, filesystemType, arch, serverName)
		}
	} else {
		// RAID setup with two disks
		if noUEFI {
			content = fmt.Sprintf(`CRYPTPASSWORD %s
DRIVE1 %s
DRIVE2 %s
SWRAID 1
SWRAIDLEVEL %d
BOOTLOADER grub
PART /boot ext4 1G
PART /     %s all crypt
IMAGE /root/images/Ubuntu-2404-noble-%s-base.tar.zst
SSHKEYS_URL /root/.ssh/authorized_keys
HOSTNAME %s`, cryptPassword, drive1, drive2, raidLevel, filesystemType, arch, serverName)
		} else {
			content = fmt.Sprintf(`CRYPTPASSWORD %s
DRIVE1 %s
DRIVE2 %s
SWRAID 1
SWRAIDLEVEL %d
BOOTLOADER grub
PART /boot/efi esp 512M
PART /boot ext4 1G
PART /     %s all crypt
IMAGE /root/images/Ubuntu-2404-noble-%s-base.tar.zst
SSHKEYS_URL /root/.ssh/authorized_keys
HOSTNAME %s`, cryptPassword, drive1, drive2, raidLevel, filesystemType, arch, serverName)
		}
	}

	return content
}

// buildK3SScript generates K3S installation script from parameters
func buildK3SScript(plan configurationModel, ctx context.Context) string {
	if plan.K3SToken.IsNull() || plan.K3SToken.IsUnknown() || plan.K3SURL.IsNull() || plan.K3SURL.IsUnknown() {
		tflog.Warn(ctx, "K3S parameters not provided, skipping K3S installation")
		return "echo 'K3S parameters not provided, skipping K3S installation'"
	}

	k3sToken := plan.K3SToken.ValueString()
	k3sURL := plan.K3SURL.ValueString()

	var script strings.Builder
	script.WriteString("echo 'Installing K3S agent...'\n")

	// Build kubelet arguments
	var kubeletArgs []string
	needsFlannelIface := false

	// Add node IP if local IP is provided (use private VLAN IP for cluster communication)
	if !plan.LocalIP.IsNull() && !plan.LocalIP.IsUnknown() {
		localIP := plan.LocalIP.ValueString()
		kubeletArgs = append(kubeletArgs, fmt.Sprintf("--node-ip=%s", localIP))
		tflog.Info(ctx, "K3S will use local IP for node communication", map[string]interface{}{
			"local_ip": localIP,
		})

		// Add external IP if server IP is provided
		if !plan.ServerIP.IsNull() && !plan.ServerIP.IsUnknown() {
			externalIP := plan.ServerIP.ValueString()
			kubeletArgs = append(kubeletArgs, fmt.Sprintf("--node-external-ip=%s", externalIP))
			tflog.Info(ctx, "K3S will use server IP as external IP", map[string]interface{}{
				"external_ip": externalIP,
			})
		}

		// Mark that we need to add flannel interface (will be added dynamically in the script)
		needsFlannelIface = true
		tflog.Info(ctx, "K3S will use VLAN interface for Flannel overlay network", map[string]interface{}{
			"flannel_iface": "$(default_interface).4001 (dynamic)",
		})
	}

	kubeletArgs = append(kubeletArgs, "--kubelet-arg=\"--cloud-provider=external\"")

	// Add node labels
	if !plan.NodeLabels.IsNull() && !plan.NodeLabels.IsUnknown() {
		var nodeLabels []nodeLabelModel
		plan.NodeLabels.ElementsAs(ctx, &nodeLabels, false)
		for _, label := range nodeLabels {
			if !label.Name.IsNull() && !label.Value.IsNull() {
				kubeletArgs = append(kubeletArgs, fmt.Sprintf("--node-label %s=%s", label.Name.ValueString(), label.Value.ValueString()))
			}
		}
	}

	// Add taints
	if !plan.Taints.IsNull() && !plan.Taints.IsUnknown() {
		var taints []types.String
		plan.Taints.ElementsAs(ctx, &taints, false)
		for _, taint := range taints {
			if !taint.IsNull() && !taint.IsUnknown() {
				kubeletArgs = append(kubeletArgs, fmt.Sprintf("--kubelet-arg=register-with-taints=%s", taint.ValueString()))
			}
		}
	}

	// Add CPU manager arguments if enabled
	if !plan.CPUManager.IsNull() && !plan.CPUManager.IsUnknown() && plan.CPUManager.ValueBool() {
		kubeletArgs = append(kubeletArgs, "--kubelet-arg=cpu-manager-policy=static")
		kubeletArgs = append(kubeletArgs, "--kubelet-arg=cpu-manager-reconcile-period=5s")
		kubeletArgs = append(kubeletArgs, "--kubelet-arg=system-reserved=cpu=1")
		kubeletArgs = append(kubeletArgs, "--kubelet-arg=kube-reserved=cpu=1")
	}

	// Build the complete K3S installation command
	// If we need flannel interface, detect it dynamically at runtime
	if needsFlannelIface {
		script.WriteString("\n# Detect VLAN interface for Flannel\n")
		script.WriteString("DEFAULT_IFACE=$(ip route | grep default | awk '{print $5}' | head -1)\n")
		script.WriteString("if [ -z \"$DEFAULT_IFACE\" ]; then\n")
		script.WriteString("  echo 'ERROR: Could not detect default network interface'\n")
		script.WriteString("  exit 1\n")
		script.WriteString("fi\n")
		script.WriteString("VLAN_IFACE=\"${DEFAULT_IFACE}.4001\"\n")
		script.WriteString("echo \"Detected VLAN interface: $VLAN_IFACE\"\n")
		script.WriteString("\n# Verify VLAN interface exists\n")
		script.WriteString("if ! ip link show \"$VLAN_IFACE\" >/dev/null 2>&1; then\n")
		script.WriteString("  echo \"ERROR: VLAN interface $VLAN_IFACE does not exist\"\n")
		script.WriteString("  echo \"Available interfaces:\"\n")
		script.WriteString("  ip link show\n")
		script.WriteString("  exit 1\n")
		script.WriteString("fi\n")
		script.WriteString("echo \"✓ VLAN interface $VLAN_IFACE is available\"\n\n")
	}

	// Pin the version when asked. Unpinned, get.k3s.io serves the newest release,
	// which a kubelet may not be: it must never be newer than the API server.
	k3sVersionEnv := ""
	if !plan.K3SVersion.IsNull() && !plan.K3SVersion.IsUnknown() && plan.K3SVersion.ValueString() != "" {
		k3sVersionEnv = fmt.Sprintf("INSTALL_K3S_VERSION=%q ", plan.K3SVersion.ValueString())
		tflog.Info(ctx, "K3S version pinned", map[string]interface{}{
			"k3s_version": plan.K3SVersion.ValueString(),
		})
	} else {
		tflog.Warn(ctx, "k3s_version not set - installing the latest release from get.k3s.io, which may be newer than the control plane")
	}

	script.WriteString(fmt.Sprintf("curl -sfL https://get.k3s.io | %sK3S_URL=\"%s\" K3S_TOKEN=%s \\\n", k3sVersionEnv, k3sURL, k3sToken))
	script.WriteString("  sh -s - \\\n")

	// Add all kubelet arguments
	for _, arg := range kubeletArgs {
		script.WriteString(fmt.Sprintf("  %s \\\n", arg))
	}

	// Add flannel interface dynamically if needed
	if needsFlannelIface {
		script.WriteString("  --flannel-iface=\"$VLAN_IFACE\" \\\n")
	}

	// Remove the trailing backslash and newline from the last argument
	scriptStr := script.String()
	if strings.HasSuffix(scriptStr, " \\\n") {
		scriptStr = strings.TrimSuffix(scriptStr, " \\\n") + "\n"
	}

	scriptStr += "echo 'K3S installation completed'\n"

	return scriptStr
}

// buildDockerScript generates Docker installation script from parameters
func buildDockerScript(plan configurationModel, ctx context.Context) string {
	if plan.InstallDocker.IsNull() || plan.InstallDocker.IsUnknown() || !plan.InstallDocker.ValueBool() {
		tflog.Info(ctx, "Docker installation not requested, skipping")
		return "echo 'Docker installation not requested, skipping'"
	}

	tflog.Info(ctx, "Docker installation requested, generating installation script")

	return `echo "Installing Docker..."

# Remove any old Docker packages
apt-get remove -y docker docker-engine docker.io containerd runc 2>/dev/null || true

# Update package index
apt-get update

# Install prerequisites
apt-get install -y \
    ca-certificates \
    curl \
    gnupg \
    lsb-release

# Add Docker's official GPG key
mkdir -p /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/ubuntu/gpg | gpg --dearmor -o /etc/apt/keyrings/docker.gpg
chmod a+r /etc/apt/keyrings/docker.gpg

# Set up the Docker repository
echo \
  "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu \
  $(lsb_release -cs) stable" | tee /etc/apt/sources.list.d/docker.list > /dev/null

# Update package index again
apt-get update

# Install Docker Engine, containerd, and Docker Compose
apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin

# Enable and start Docker service
systemctl enable docker
systemctl start docker

# Verify Docker installation
if docker --version && docker compose version; then
    echo "✓ Docker installed successfully"
    docker --version
    docker compose version
else
    echo "⚠ Warning: Docker installation may have issues"
fi

echo "Docker installation completed"
`
}

func (r *configurationResource) configure(fp []string, ip string, plan configurationModel, ctx context.Context) (string, string) {
	return r.configureWithForce(fp, ip, plan, ctx, false)
}

func (r *configurationResource) configureForce(fp []string, ip string, plan configurationModel, ctx context.Context) (string, string) {
	return r.configureWithForce(fp, ip, plan, ctx, true)
}

func (r *configurationResource) configureWithForce(fp []string, ip string, plan configurationModel, ctx context.Context, forceReinstall bool) (string, string) {

	summary, error := r.preInstall(fp, ip, plan, ctx, forceReinstall)
	if error != "" {
		return summary, error
	}

	summary, error = r.postInstallFirstRun(fp, ip, plan, ctx)
	if error != "" {
		return summary, error
	}

	tflog.Info(ctx, "configuration finished", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_name":   plan.ServerName.ValueString(),
		"ip":            plan.ServerIP.ValueString(),
	})

	return "", ""
}

// osAlreadyInstalled returns true when the server is already booted into the
// installed OS (not Hetzner rescue). Rescue environments always expose /.oldroot
// on the NFS mount; the real OS never does.
//
// ponytail: SSH connect timeout is short — if the server is mid-boot or off,
// this returns false and the caller falls through to the normal rescue+install
// path, which is always safe.
func osAlreadyInstalled(ip string, auth sshx.Auth) bool {
	conn, closeFn, err := sshx.Connect(sshx.Conn{
		Host:                  ip,
		User:                  "root",
		Timeout:               15 * time.Second,
		Auth:                  auth,
		InsecureIgnoreHostKey: true,
	})
	if err != nil {
		return false
	}
	defer closeFn()
	out, err := sshx.Run(conn, "test -e /.oldroot && echo rescue || echo os")
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) == "os"
}

func (r *configurationResource) preInstall(fp []string, ip string, plan configurationModel, ctx context.Context, forceReinstall bool) (string, string) {

	// Skip the rescue+installimage cycle if the OS is already booted AND we
	// aren't being asked to force a reinstall (e.g. version bump).
	// This prevents a full RAID resync on every retry when only postInstallFirstRun failed.
	if !forceReinstall && osAlreadyInstalled(ip, sshx.AuthFromAgent()) {
		tflog.Info(ctx, "OS already installed, skipping rescue+installimage", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"server_ip":     ip,
		})
		return "", ""
	}

	tflog.Info(ctx, "activating rescue mode", map[string]interface{}{
		"server_number":         plan.ServerNumber.ValueInt64(),
		"authorized_keys_count": len(fp),
	})

	_, err := r.providerData.Client.ActivateRescue(int(plan.ServerNumber.ValueInt64()), client.RescueParams{
		OS:            "linux",
		AuthorizedFPs: fp,
	})
	if err != nil {
		return "activate rescue failed", err.Error()
	}

	tflog.Info(ctx, "rescue mode activated", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	// 4) Reset into Rescue
	tflog.Info(ctx, "resetting server to rescue mode", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
	})

	if err := r.providerData.Client.Reset(int(plan.ServerNumber.ValueInt64()), "hw"); err != nil {
		return "reset failed", err.Error()
	}

	tflog.Info(ctx, "server reset completed", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
	})

	// Servers with failed drives can spend ~10min in POST (BIOS times out probing each
	// dead controller) before PXE even starts, so 5min is not enough to reach rescue.
	waitMin := int64(15)
	tflog.Info(ctx, "waiting for SSH to become available", map[string]interface{}{
		"server_number":   plan.ServerNumber.ValueInt64(),
		"server_ip":       ip,
		"timeout_minutes": waitMin,
	})

	if err := waitTCP(ip+":22", time.Duration(waitMin)*time.Minute); err != nil {
		return "rescue ssh timeout", err.Error()
	}

	tflog.Info(ctx, "SSH is now available", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	// 6) SSH/SFTP upload
	tflog.Info(ctx, "establishing SSH connection", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	if len(fp) == 0 {
		return "no ssh keys", "At least one rescue_authorized_key_fingerprint is required for SSH access"
	}
	tflog.Info(ctx, "establishing SSH connection with agent")
	connAuth := sshx.AuthFromAgent()
	conn, closeFn, err := sshx.Connect(sshx.Conn{Host: ip, User: "root", Timeout: 3 * time.Minute, Auth: connAuth, InsecureIgnoreHostKey: true})
	if err != nil {
		return "ssh connect", err.Error()
	}
	defer closeFn()

	tflog.Info(ctx, "SSH connection established", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	// Detect available disks
	tflog.Info(ctx, "detecting available disks", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
	})

	diskOutput, err := sshx.Run(conn, "lsblk -d -b -o NAME,SIZE,TYPE | grep disk")
	if err != nil {
		return "disk detection failed", fmt.Sprintf("Failed to detect disks: %v", err)
	}

	// Parse disk output to get 1, 2, 3, or 4 disks
	diskLines := strings.Split(strings.TrimSpace(diskOutput), "\n")
	if len(diskLines) < 1 || len(diskLines) > 4 {
		return "invalid disk count", fmt.Sprintf("Expected 1-4 disks, found %d disks: %s", len(diskLines), diskOutput)
	}

	// Parse disk information (name and size in bytes)
	type diskInfo struct {
		name      string
		sizeBytes int64
	}
	var disks []diskInfo

	for _, line := range diskLines {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return "disk parsing error", fmt.Sprintf("Could not parse disk line: %s", line)
		}

		// Parse size in bytes
		var sizeBytes int64
		if _, err := fmt.Sscanf(fields[1], "%d", &sizeBytes); err != nil {
			return "disk size parsing error", fmt.Sprintf("Could not parse disk size from line: %s", line)
		}

		disks = append(disks, diskInfo{
			name:      "/dev/" + fields[0],
			sizeBytes: sizeBytes,
		})
	}

	// Sort disks by size (descending)
	for i := 0; i < len(disks)-1; i++ {
		for j := 0; j < len(disks)-i-1; j++ {
			if disks[j].sizeBytes < disks[j+1].sizeBytes {
				disks[j], disks[j+1] = disks[j+1], disks[j]
			}
		}
	}

	// Select disks based on count:
	// 1 disk:  use single disk (no RAID)
	// 2 disks: use both (RAID)
	// 3 disks: use only the largest (no RAID), wipe the 2 smaller
	// 4 disks: use the 2 largest (RAID)
	var drive1, drive2 string
	var unusedDisks []string

	if len(disks) == 1 {
		// Use single disk (no RAID)
		drive1 = disks[0].name
		drive2 = "" // No second drive
		tflog.Info(ctx, "selected single disk (no RAID)", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"drive1":        drive1,
			"drive1_bytes":  disks[0].sizeBytes,
		})
		// No unused disks
	} else if len(disks) == 2 {
		// Use both disks for RAID
		drive1 = disks[0].name
		drive2 = disks[1].name
		tflog.Info(ctx, "selected 2 disks for RAID", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"drive1":        drive1,
			"drive1_bytes":  disks[0].sizeBytes,
			"drive2":        drive2,
			"drive2_bytes":  disks[1].sizeBytes,
		})
		// No unused disks
	} else if len(disks) == 3 {
		// Use only the largest disk (no RAID)
		drive1 = disks[0].name
		drive2 = "" // No second drive
		// Mark the 2 smaller disks as unused - IMPORTANT: wipe these BEFORE installimage
		unusedDisks = []string{disks[1].name, disks[2].name}
		tflog.Info(ctx, "selected largest disk only (no RAID)", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"drive1":        drive1,
			"drive1_bytes":  disks[0].sizeBytes,
			"unused_disks":  unusedDisks,
		})
	} else if len(disks) == 4 {
		// Use the 2 largest disks for RAID
		drive1 = disks[0].name
		drive2 = disks[1].name
		// Mark the 2 smaller disks as unused
		unusedDisks = []string{disks[2].name, disks[3].name}
		tflog.Info(ctx, "selected 2 largest disks for RAID", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"drive1":        drive1,
			"drive1_bytes":  disks[0].sizeBytes,
			"drive2":        drive2,
			"drive2_bytes":  disks[1].sizeBytes,
			"unused_disks":  unusedDisks,
		})
	}

	// Generate autosetup content from parameters
	serverName := plan.ServerName.ValueString()
	arch := plan.Arch.ValueString()
	cryptPassword := plan.CryptPassword.ValueString()

	// Default raid level to 1 if not specified
	raidLevel := int64(1)
	if !plan.RaidLevel.IsNull() && !plan.RaidLevel.IsUnknown() {
		raidLevel = plan.RaidLevel.ValueInt64()
	}

	tflog.Info(ctx, "generating autosetup configuration", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_name":   serverName,
		"arch":          arch,
		"raid_level":    raidLevel,
		"using_raid":    drive2 != "",
	})

	// Check no_uefi parameter
	noUEFI := false
	if !plan.NoUEFI.IsNull() && !plan.NoUEFI.IsUnknown() {
		noUEFI = plan.NoUEFI.ValueBool()
	}

	// Default filesystem type to ext4 if not specified
	filesystemType := "ext4"
	if !plan.FilesystemType.IsNull() && !plan.FilesystemType.IsUnknown() {
		filesystemType = plan.FilesystemType.ValueString()
	}

	// Wipe unused disks BEFORE running installimage to prevent confusion
	if len(unusedDisks) > 0 {
		tflog.Info(ctx, "wiping unused disks before installation", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"unused_disks":  unusedDisks,
		})

		for _, disk := range unusedDisks {
			// Stop any RAID arrays on this disk
			wipeCmd := fmt.Sprintf(`
				# Unmount any partitions
				umount -f %s* 2>/dev/null || true
				umount -f %sp* 2>/dev/null || true

				# Remove from RAID arrays
				mdadm --stop --scan 2>/dev/null || true
				mdadm --zero-superblock %s 2>/dev/null || true
				for part in %s* %sp*; do
					[ -b "$part" ] && mdadm --zero-superblock "$part" 2>/dev/null || true
				done

				# Wipe the disk
				dd if=/dev/zero of=%s bs=1M count=100 2>/dev/null || true
				wipefs -a %s 2>/dev/null || true

				echo "Wiped disk %s"
			`, disk, disk, disk, disk, disk, disk, disk, disk)

			if _, err := sshx.Run(conn, wipeCmd); err != nil {
				tflog.Warn(ctx, "failed to wipe unused disk", map[string]interface{}{
					"server_number": plan.ServerNumber.ValueInt64(),
					"disk":          disk,
					"error":         err.Error(),
				})
			}
		}

		tflog.Info(ctx, "unused disks wiped successfully", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"unused_disks":  unusedDisks,
		})
	}

	autosetupContent := buildAutosetupContent(serverName, arch, cryptPassword, filesystemType, raidLevel, drive1, drive2, noUEFI)

	tflog.Info(ctx, "uploading autosetup configuration", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"config_size":   len(autosetupContent),
	})

	if err := sshx.Upload(conn, "/root/setup.conf", []byte(autosetupContent), 0600); err != nil {
		return "upload autosetup", err.Error()
	}

	tflog.Info(ctx, "autosetup configuration uploaded", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
	})

	// Generate postinstall script with the correct password and unused disks list
	postinstallContent := strings.ReplaceAll(postinstallScript, "SECRETPASSWORDREPLACEME", cryptPassword)

	// Create a space-separated list of unused disks for the script
	unusedDisksStr := strings.Join(unusedDisks, " ")
	postinstallContent = strings.ReplaceAll(postinstallContent, "UNUSEDDISKSREPLACEME", unusedDisksStr)

	tflog.Info(ctx, "uploading postinstall script", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"script_size":   len(postinstallContent),
		"unused_disks":  unusedDisksStr,
	})

	if err := sshx.Upload(conn, "/root/post-install.sh", []byte(postinstallContent), 0700); err != nil {
		return "upload post-install", err.Error()
	}

	tflog.Info(ctx, "setting postinstall script permissions", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
	})

	if _, err := sshx.Run(conn, "chmod +x /root/post-install.sh || true"); err != nil {
		tflog.Warn(ctx, "failed to set postinstall script permissions", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"error":         err.Error(),
		})
	}

	// 7) Run installimage and reboot
	tflog.Info(ctx, "starting installimage process", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	if _, err := sshx.Run(conn, "/root/.oldroot/nfs/install/installimage -a -c /root/setup.conf -x /root/post-install.sh"); err != nil {
		return "installimage failed", err.Error()
	}

	tflog.Info(ctx, "all completed, rebooting server", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	_, err = sshx.Run(conn, "reboot || systemctl reboot || shutdown -r now || true")
	if err != nil {
		tflog.Warn(ctx, "failed to issue reboot command", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"error":         err.Error(),
		})
	}

	// 8) Wait for OS SSH to come back
	tflog.Info(ctx, "waiting for OS to boot after installation", map[string]interface{}{
		"server_number":   plan.ServerNumber.ValueInt64(),
		"server_ip":       ip,
		"timeout_minutes": waitMin,
	})

	time.Sleep(10 * time.Second)
	if err := waitTCP(ip+":22", time.Duration(waitMin)*time.Minute); err != nil {
		tflog.Warn(ctx, "initial OS boot timeout, retrying with extended timeout", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"server_ip":     ip,
			"error":         err.Error(),
		})

		// give a little more
		if err2 := waitTCP(ip+":22", 15*time.Minute); err2 != nil {
			return "os ssh timeout", fmt.Sprintf("%v / %v", err, err2)
		}
	}

	tflog.Info(ctx, "OS is now available via SSH", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	return "", ""
}

func (r *configurationResource) postInstallFirstRun(fp []string, ip string, plan configurationModel, ctx context.Context) (string, string) {

	tflog.Info(ctx, "establishing SSH connection", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	var auth sshx.Auth
	if len(fp) > 0 {
		tflog.Info(ctx, "establishing SSH connection with agent")
		auth = sshx.AuthFromAgent()
	} else {
		return "no ssh keys", "At least one rescue_authorized_key_fingerprint is required for SSH access"
	}
	conn, closeFn2, err := sshx.Connect(sshx.Conn{Host: ip, User: "root", Timeout: 3 * time.Minute, Auth: auth, InsecureIgnoreHostKey: true})
	if err != nil {
		return "ssh connect", err.Error()
	}
	defer closeFn2()

	tflog.Info(ctx, "SSH connection established", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	// Add local IP configuration if provided
	localIP := ""
	if !plan.LocalIP.IsNull() && !plan.LocalIP.IsUnknown() {
		localIP = plan.LocalIP.ValueString()
	}

	// Build K3S installation script
	k3sScript := buildK3SScript(plan, ctx)

	// Build Docker installation script
	dockerScript := buildDockerScript(plan, ctx)

	postinstallFirstRunContent := strings.ReplaceAll(postinstallFirstRunScript, "LOCALIPADDRESSREPLACEME", localIP)
	postinstallFirstRunContent = strings.ReplaceAll(postinstallFirstRunContent, "# EXTRASCRIPTREPLACEME", dockerScript)

	tflog.Info(ctx, "uploading postinstall - first run script", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"script_size":   len(postinstallFirstRunContent),
	})

	if err := sshx.Upload(conn, "/root/initialize.sh", []byte(postinstallFirstRunContent), 0700); err != nil {
		return "upload initialize", err.Error()
	}

	// DON'T run initialize.sh before reboot - the network config with optional:false
	// will block the boot process. We'll run it after reboot when the system is stable.
	tflog.Info(ctx, "initialize.sh uploaded, will run after reboot", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
	})

	// Create a systemd service to run initialize.sh on first boot
	firstBootService := `[Unit]
Description=Run initialization script on first boot
After=network-online.target
Wants=network-online.target
ConditionPathExists=/root/initialize.sh
ConditionPathExists=!/var/lib/initialize-completed

[Service]
Type=oneshot
ExecStart=/usr/bin/bash /root/initialize.sh
ExecStartPost=/usr/bin/touch /var/lib/initialize-completed
StandardOutput=journal+console
StandardError=journal+console
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
`

	if err := sshx.Upload(conn, "/etc/systemd/system/initialize-firstboot.service", []byte(firstBootService), 0644); err != nil {
		tflog.Warn(ctx, "failed to upload firstboot service", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"error":         err.Error(),
		})
	}

	// Enable the service to run on next boot
	if _, err := sshx.Run(conn, "systemctl enable initialize-firstboot.service"); err != nil {
		tflog.Warn(ctx, "failed to enable firstboot service", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"error":         err.Error(),
		})
	}

	// Close the current SSH connection before rebooting
	closeFn2()

	// Issue reboot command via SSH (non-blocking)
	tflog.Info(ctx, "initiating server reboot", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	// Quick SSH connection just to issue the reboot command
	rebootConn, rebootCloseFn, err := sshx.Connect(sshx.Conn{Host: ip, User: "root", Timeout: 30 * time.Second, Auth: auth, InsecureIgnoreHostKey: true})
	if err != nil {
		return "reboot ssh connect", err.Error()
	}

	// Send reboot command (this will likely cause the connection to drop)
	_, _ = sshx.Run(rebootConn, "nohup reboot > /dev/null 2>&1 &")
	rebootCloseFn()

	// Wait for system to go down and come back up
	tflog.Info(ctx, "waiting for server to reboot", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	// Wait a bit for the reboot to start
	time.Sleep(10 * time.Second)

	// Wait for SSH port to become available again
	// Increased timeout to 20 minutes because:
	// - System needs to boot
	// - LUKS decryption happens
	// - Network configuration with optional:false blocks boot
	// - Initialize script runs and configures VLAN (up to 2 minutes)
	// - SSH daemon starts
	tflog.Info(ctx, "waiting for SSH to become available (timeout: 20 minutes)", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	if err := waitTCP(ip+":22", 20*time.Minute); err != nil {
		return "reboot ssh timeout", fmt.Sprintf("SSH did not come up within 20 minutes after reboot. This could indicate:\n"+
			"1. System failed to boot\n"+
			"2. LUKS auto-unlock failed\n"+
			"3. Network configuration with optional:false is blocking boot\n"+
			"4. You may need to access via emergency SSH on port 2222\n"+
			"Original error: %v", err)
	}

	tflog.Info(ctx, "server back online after reboot, waiting for network connectivity", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	// Establish new SSH connection for post-reboot tasks.
	// waitTCP only proves something is listening on 22; sshd routinely accepts the
	// connection and resets it mid-handshake while the host is still coming up, so
	// a single attempt here fails the whole apply after a successful install.
	postRebootConn, postRebootCloseFn, err := connectWithRetry(ip, auth, 10*time.Minute)
	if err != nil {
		return "post-reboot ssh connect", err.Error()
	}
	defer postRebootCloseFn()

	// Wait for the initialize-firstboot service to complete
	tflog.Info(ctx, "waiting for initialization script to complete", map[string]interface{}{
		"server_number": plan.ServerNumber.ValueInt64(),
		"server_ip":     ip,
	})

	waitForInitScript := `
#!/bin/bash
MAX_WAIT=900  # 15 minutes max
ELAPSED=0

echo "Waiting for initialize-firstboot.service to complete..."
while [ $ELAPSED -lt $MAX_WAIT ]; do
    # Check if the service has completed
    if systemctl is-active initialize-firstboot.service >/dev/null 2>&1; then
        echo "Service is still running... ($ELAPSED/$MAX_WAIT seconds)"
        sleep 5
        ELAPSED=$((ELAPSED + 5))
        continue
    fi

    # Check if completion marker exists
    if [ -f /var/lib/initialize-completed ]; then
        echo "✓ Initialization completed successfully"
        exit 0
    fi

    # Check if service failed
    if systemctl is-failed initialize-firstboot.service >/dev/null 2>&1; then
        echo "⚠ WARNING: initialize-firstboot.service failed"
        echo "Service status:"
        systemctl status initialize-firstboot.service || true
        echo ""
        echo "Service logs:"
        journalctl -u initialize-firstboot.service -n 50 || true
        exit 1
    fi

    sleep 2
    ELAPSED=$((ELAPSED + 2))
done

echo "⚠ WARNING: Initialization script did not complete within $MAX_WAIT seconds"
exit 1
`

	if _, err := sshx.Run(postRebootConn, waitForInitScript); err != nil {
		return "initialize-firstboot failed", fmt.Sprintf("initialize-firstboot.service did not complete: %v", err)
	}

	// Derive ping target from k3s_url (host portion) to verify VLAN connectivity.
	pingTarget := ""
	if !plan.K3SURL.IsNull() && !plan.K3SURL.IsUnknown() {
		if u, err := url.Parse(plan.K3SURL.ValueString()); err == nil {
			pingTarget = u.Hostname()
		}
	}
	if pingTarget != "" {
		pingScript := fmt.Sprintf(`
#!/bin/bash
PING_COUNT=0
MAX_PING_ATTEMPTS=60  # 5 minutes max

echo "Waiting for ping to %s to succeed..."
while ! ping -c 1 -W 2 %s > /dev/null 2>&1; do
    PING_COUNT=$((PING_COUNT + 1))
    if [ $PING_COUNT -ge $MAX_PING_ATTEMPTS ]; then
        echo "Error: Failed to ping %s after $MAX_PING_ATTEMPTS attempts"
        exit 1
    fi
    echo "Attempt $PING_COUNT/$MAX_PING_ATTEMPTS: Waiting for network connectivity..."
    sleep 5
done
echo "✓ Successfully pinged %s, network is ready"
`, pingTarget, pingTarget, pingTarget, pingTarget)

		tflog.Info(ctx, "checking network connectivity", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"server_ip":     ip,
			"ping_target":   pingTarget,
		})

		if _, err := sshx.Run(postRebootConn, pingScript); err != nil {
			return "ping check failed", fmt.Sprintf("VLAN connectivity to %s failed: %v", pingTarget, err)
		}
	} else {
		tflog.Info(ctx, "skipping ping check: k3s_url not set", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
		})
	}

	// Now run the K3S installation script
	if k3sScript != "" && !strings.Contains(k3sScript, "skipping K3S installation") {
		tflog.Info(ctx, "installing K3S", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"server_ip":     ip,
		})

		if _, err := sshx.Run(postRebootConn, k3sScript); err != nil {
			return "k3s installation failed", err.Error()
		}

		tflog.Info(ctx, "K3S installation completed successfully", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
			"server_ip":     ip,
		})
	} else {
		tflog.Info(ctx, "K3S installation skipped", map[string]interface{}{
			"server_number": plan.ServerNumber.ValueInt64(),
		})
	}

	return "", ""
}
