/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright The KubeVirt Authors.
 *
 */

package scp

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/virtctl/clientconfig"
	"kubevirt.io/kubevirt/pkg/virtctl/ssh"
	"kubevirt.io/kubevirt/pkg/virtctl/templates"
)

const (
	recursiveFlag, recursiveFlagShort = "recursive", "r"
	preserveFlag                      = "preserve"
)

type scp struct {
	options   *ssh.SSHOptions
	recursive bool
	preserve  bool
}

type LocalArgument struct {
	Path string
}

type RemoteArgument struct {
	Kind      string
	Namespace string
	Name      string
	Username  string
	Path      string
}

func NewSCP(opts *ssh.SSHOptions, recursive, preserve bool) *scp {
	return &scp{
		options:   opts,
		recursive: recursive,
		preserve:  preserve,
	}
}

func NewCommand() *cobra.Command {
	log.InitializeLogging("scp")
	c := NewSCP(ssh.DefaultSSHOptions(), false, false)

	const argCount = 2
	cmd := &cobra.Command{
		Use:     "scp (VM|VMI)",
		Short:   "SCP files from/to a virtual machine instance.",
		Example: usage(),
		Args:    cobra.ExactArgs(argCount),
		RunE:    c.run,
	}

	ssh.AddCommandlineArgs(cmd.Flags(), c.options)
	cmd.Flags().BoolVarP(&c.recursive, recursiveFlag, recursiveFlagShort, c.recursive,
		"Recursively copy entire directories")
	cmd.Flags().BoolVar(&c.preserve, preserveFlag, c.preserve,
		"Preserves modification times, access times, and modes from the original file.")
	cmd.SetUsageTemplate(templates.UsageTemplate())
	return cmd
}

func (o *scp) run(cmd *cobra.Command, args []string) error {
	_, namespace, _, err := clientconfig.ClientAndNamespaceFromContext(cmd.Context())
	if err != nil {
		return err
	}

	local, remote, toRemote, err := prepareCommand(cmd, namespace, o.options, args)
	if err != nil {
		return err
	}

	clientArgs := o.BuildSCPTarget(local, remote, toRemote)
	return ssh.LocalClientCmd("scp", ssh.LocalClientCmdOptions{
		Kind:        remote.Kind,
		Namespace:   remote.Namespace,
		Name:        remote.Name,
		SSHOptions:  o.options,
		ClientArgs:  clientArgs,
		GlobalFlags: ssh.GlobalFlagsFromCmd(cmd),
	}).Run()
}

func (o *scp) BuildSCPTarget(local *LocalArgument, remote *RemoteArgument, toRemote bool) []string {
	target := strings.Builder{}
	if o.options.SSHUsername != "" {
		target.WriteString(o.options.SSHUsername)
		target.WriteRune('@')
	}
	target.WriteString(remote.Kind)
	target.WriteRune('.')
	target.WriteString(remote.Name)
	target.WriteRune('.')
	target.WriteString(remote.Namespace)
	target.WriteRune(':')
	target.WriteString(remote.Path)

	var opts []string
	if o.recursive {
		opts = append(opts, "-r")
	}
	if o.preserve {
		opts = append(opts, "-p")
	}
	if toRemote {
		opts = append(opts, local.Path, target.String())
	} else {
		opts = append(opts, target.String(), local.Path)
	}
	return opts
}

func prepareCommand(
	cmd *cobra.Command,
	fallbackNamespace string,
	opts *ssh.SSHOptions,
	args []string,
) (*LocalArgument, *RemoteArgument, bool, error) {
	opts.IdentityFilePathProvided = cmd.Flags().Changed(ssh.IdentityFilePathFlag)

	local, remote, toRemote, err := ParseTarget(args[0], args[1], runtime.GOOS)
	if err != nil {
		return nil, nil, false, err
	}

	if remote.Namespace == "" {
		remote.Namespace = fallbackNamespace
	}

	if remote.Username != "" {
		opts.SSHUsername = remote.Username
	}

	return local, remote, toRemote, nil
}

func usage() string {
	return `  # Copy a file to the remote home folder of user jdoe
  {{ProgramName}} scp myfile.bin jdoe@vmi/testvmi:myfile.bin

  # Copy a directory to the remote home folder of user jdoe
  {{ProgramName}} scp --recursive ~/mydir/ jdoe@vmi/testvmi:./mydir

  # Copy a file to the remote home folder of user jdoe without specifying a file name on the target
  {{ProgramName}} scp myfile.bin jdoe@vmi/testvmi:.

  # Copy a file to 'testvmi' in 'mynamespace' namespace
  {{ProgramName}} scp myfile.bin jdoe@vmi/testvmi/mynamespace:myfile.bin

  # Copy a file from the remote location to a local folder
  {{ProgramName}} scp jdoe@vmi/testvmi:myfile.bin ~/myfile.bin`
}

// ParseTarget splits the scp arguments into the local and the remote location.
// goos is the operating system virtctl runs on, used to recognize local Windows paths.
func ParseTarget(source, destination, goos string) (*LocalArgument, *RemoteArgument, bool, error) {
	sourceIsRemote := isRemoteLocation(source, goos)
	destinationIsRemote := isRemoteLocation(destination, goos)

	if sourceIsRemote && destinationIsRemote {
		return nil, nil, false, fmt.Errorf(
			"copying from a remote location to another remote location is not supported: %q to %q",
			source, destination,
		)
	}

	if !sourceIsRemote && !destinationIsRemote {
		return nil, nil, false, fmt.Errorf(
			"none of the two provided locations seems to be a remote location: %q to %q",
			source, destination,
		)
	}

	toRemote := false
	if destinationIsRemote {
		source, destination = destination, source
		toRemote = true
	}

	const partsCount = 2
	split := strings.SplitN(source, ":", partsCount)
	if len(split) != partsCount {
		return nil, nil, toRemote, fmt.Errorf("invalid remote argument format: %q", source)
	}

	remote := &RemoteArgument{
		Path: split[1],
	}
	local := &LocalArgument{
		Path: destination,
	}
	var err error
	remote.Kind, remote.Namespace, remote.Name, remote.Username, err = ssh.ParseTarget(split[0])
	if err != nil {
		return nil, nil, false, err
	}

	return local, remote, toRemote, nil
}

// isRemoteLocation reports whether location refers to a VM or VMI, which is
// written as [username@]type/name[/namespace]:path. On Windows, local paths
// such as C:\file, C:/file or C:file also contain a colon after the drive letter.
func isRemoteLocation(location, goos string) bool {
	if goos == "windows" && hasWindowsDriveLetter(location) {
		return false
	}
	return strings.Contains(location, ":")
}

// hasWindowsDriveLetter reports whether path starts with a drive letter such as
// C:. A remote location can't start this way, because its target must be type/name.
func hasWindowsDriveLetter(path string) bool {
	if len(path) < 2 || path[1] != ':' {
		return false
	}
	letter := path[0]
	return (letter >= 'a' && letter <= 'z') || (letter >= 'A' && letter <= 'Z')
}
